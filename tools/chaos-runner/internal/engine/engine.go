package engine

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand/v2"
	"sort"
	"sync"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/health"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/journal"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/reaper"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

// Config configures the chaos orchestration Engine.
type Config struct {
	RunID          string
	Mode           string
	Seed           int64
	Shuffle        bool
	Repeat         int
	DryRun         bool
	NoAutoRecover  bool
	RunnerMeta     recorder.RunnerMeta
	HealthProfiles map[string]health.Profile
}

// Engine executes chaos experiments across local and cluster inventories.
type Engine struct {
	env     fault.Env
	reg     *fault.Registry
	journal journal.Journal
	rec     recorder.Recorder
	gate    *health.Gate
	cfg     Config
}

// New constructs an Engine.
func New(
	env fault.Env,
	reg *fault.Registry,
	j journal.Journal,
	rec recorder.Recorder,
	gate *health.Gate,
	cfg Config,
) *Engine {
	if gate == nil {
		gate = health.NewGate()
	}
	if cfg.Mode == "" {
		cfg.Mode = scenario.ModeFastDemo
	}
	if cfg.Repeat <= 0 {
		cfg.Repeat = 1
	}
	return &Engine{
		env:     env,
		reg:     reg,
		journal: j,
		rec:     rec,
		gate:    gate,
		cfg:     cfg,
	}
}

// Reconcile reverts any pending WAL handles left by a crashed runner and emits reverted_by_recover records.
func (e *Engine) Reconcile(ctx context.Context) ([]recorder.Record, error) {
	if e.journal == nil {
		return nil, nil
	}
	pending, err := e.journal.Pending()
	if err != nil {
		return nil, fmt.Errorf("read pending WAL: %w", err)
	}
	if len(pending) == 0 {
		return nil, nil
	}

	inv := e.env.Inventory()
	clk := e.env.Clock()
	var records []recorder.Record

	// Revert in reverse order of acquisition.
	for i := len(pending) - 1; i >= 0; i-- {
		h := pending[i]
		now := clk.Now()
		f, ok := e.reg.Get(h.FaultType)
		var revErr error
		if !ok {
			revErr = fmt.Errorf("unknown fault type %q during recover", h.FaultType)
		} else {
			revErr = f.Revert(ctx, e.env, &h)
		}
		if h.Target.Host != "" {
			if hostCfg, exists := inv.HostByName(h.Target.Host); exists {
				isLocal := hostCfg.Connection.Driver == inventory.DriverLocal
				_ = reaper.Disarm(ctx, e.env.Exec(h.Target.Host), inv.StateDir, h.ID, isLocal)
			}
		}

		outcome := journal.OutcomeRevertedByRecover
		status := recorder.StatusRevertedByRecover
		if revErr != nil {
			outcome = journal.OutcomeRevertFailed
		}
		if err := e.journal.End(h.ID, outcome); err != nil {
			return records, err
		}

		revertedAt := clk.Now()
		rec := recorder.Record{
			SchemaVersion:   recorder.SchemaVersion,
			RunID:           e.cfg.RunID,
			ExperimentID:    h.ExperimentID,
			ScenarioID:      "RECOVER",
			Variant:         "recover",
			Mode:            e.cfg.Mode,
			Seed:            e.cfg.Seed,
			Inventory:       inv.Metadata.Name,
			InventorySHA256: inv.SHA256,
			FaultType:       h.FaultType,
			TargetHosts:     nonEmptySlice([]string{h.Target.Host}),
			Faults: []recorder.FaultRecord{{
				FaultID:     h.FaultID,
				FaultType:   h.FaultType,
				TargetHosts: []string{h.Target.Host},
				Targets:     []inventory.TargetRef{h.Target},
				Parameters:  h.Params,
				RequestedAt: &h.CreatedAt,
				RevertedAt:  &revertedAt,
				Status:      status,
				Error:       errMsg(revErr),
			}},
			RequestedAt: &now,
			RevertedAt:  &revertedAt,
			Status:      status,
			Error:       errMsg(revErr),
			Runner:      e.cfg.RunnerMeta,
		}
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(ctx, &rec)
		}
		records = append(records, rec)
	}
	_ = e.journal.Compact()
	return records, nil
}

// Run executes all scheduled items sequentially, managing gates, WAL, injection, verification, and cleanup.
func (e *Engine) Run(ctx context.Context, items []ScheduledItem) ([]recorder.Record, error) {
	if !e.cfg.DryRun && !e.cfg.NoAutoRecover {
		if _, err := e.Reconcile(ctx); err != nil {
			return nil, fmt.Errorf("pre-run wal reconcile: %w", err)
		}
	}

	var results []recorder.Record
	for _, item := range items {
		if ctx.Err() != nil {
			break
		}
		rec := e.runOne(ctx, item)
		results = append(results, rec)
		if rec.Status == recorder.StatusAborted {
			break
		}
	}
	return results, nil
}

type preparedFault struct {
	spec    scenario.FaultSpec
	plugin  fault.Fault
	handles []*fault.Handle
	record  recorder.FaultRecord
}

func (e *Engine) runOne(ctx context.Context, item ScheduledItem) recorder.Record {
	inv := e.env.Inventory()
	clk := e.env.Clock()
	inst := item.Instance
	expID := fmt.Sprintf("%s/%s/%s/r%d", e.cfg.RunID, inst.ScenarioID, inst.VariantID, item.RepeatIndex)

	timeline, err := inst.Timeline.ForMode(e.cfg.Mode)
	if err != nil {
		return e.failRecord(ctx, expID, item, recorder.StatusInjectFailed, err)
	}

	rng := rand.New(rand.NewPCG(uint64(e.cfg.Seed+int64(item.RepeatIndex)), 0x9e3779b97f4a7c15))
	logEnv := fault.NewLoggingEnv(e.env, "prepare")

	rec := recorder.Record{
		SchemaVersion:    recorder.SchemaVersion,
		RunID:            e.cfg.RunID,
		ExperimentID:     expID,
		ScenarioID:       inst.ScenarioID,
		Variant:          inst.VariantID,
		RepeatIndex:      item.RepeatIndex,
		Mode:             e.cfg.Mode,
		Seed:             e.cfg.Seed,
		Inventory:        inv.Metadata.Name,
		InventorySHA256:  inv.SHA256,
		FaultType:        primaryFaultType(inst.Faults),
		TargetHosts:      []string{},
		ExpectedSymptoms: append([]string(nil), inst.GroundTruth.ExpectedSymptoms...),
		RemediableBy:     append([]string(nil), inst.GroundTruth.RemediableBy...),
		Runner:           e.cfg.RunnerMeta,
	}

	resolveGroundTruthEntities(inv, inst.GroundTruth, rng, &rec)

	if e.cfg.DryRun {
		return e.runDryRun(ctx, &rec, inst, rng)
	}

	if e.rec != nil {
		_ = e.rec.ExperimentStarted(ctx, &rec)
	}

	// 1. Pre-experiment Steady-State Health Gate.
	gateProf := e.resolveHealthProfile(inst.HealthGate)
	preRes := e.gate.Check(ctx, logEnv, health.Config{
		Profile:  gateProf,
		StateDir: inv.StateDir,
	})
	rec.HealthGate.Pre = &recorder.GateCheckResult{
		Passed: preRes.Passed,
		At:     preRes.At,
		Reason: preRes.Reason,
	}
	if !preRes.Passed {
		rec.Status = recorder.StatusSkippedUnhealthy
		rec.Error = preRes.Reason
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(ctx, &rec)
		}
		return rec
	}

	// 2. Baseline phase (optionally switches edge-loadgen to scenario baseline wave).
	logEnv.SetPhase("baseline")
	baseStart := clk.Now()
	var loadHandle *fault.Handle
	if inst.Load != nil && inst.Load.Baseline != nil {
		lh, err := e.applyLoadProfile(ctx, logEnv, inv, rng, expID, "load-baseline", *inst.Load.Baseline, timeline.Baseline.Duration+timeline.Fault.Duration+timeline.Recovery.Duration+time.Minute)
		if err == nil {
			loadHandle = lh
		}
	}
	if err := clk.Sleep(ctx, timeline.Baseline.Duration); err != nil {
		e.revertLoadProfile(loadHandle, logEnv)
		baseEnd := clk.Now()
		rec.Phases.Baseline = &recorder.PhaseWindow{Start: baseStart, End: baseEnd}
		rec.Status = recorder.StatusAborted
		rec.Error = err.Error()
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(ctx, &rec)
		}
		return rec
	}
	baseEnd := clk.Now()
	rec.Phases.Baseline = &recorder.PhaseWindow{Start: baseStart, End: baseEnd}

	// 3. Capture phase & WAL Begin.
	logEnv.SetPhase("capture")
	reqTime := clk.Now()
	rec.RequestedAt = &reqTime

	prepared, targetHosts, prepErr := e.prepareFaults(ctx, logEnv, inv, rng, expID, inst.Faults, reqTime, timeline.Fault.Duration+30*time.Second)
	rec.TargetHosts = targetHosts
	rec.TargetNodeIDs = collectTargetNodeIDs(prepared)
	if prepErr != nil {
		e.revertPrepared(context.Background(), logEnv, prepared, inv, nil)
		e.revertLoadProfile(loadHandle, logEnv)
		rec.Status = recorder.StatusInjectFailed
		rec.Error = prepErr.Error()
		rec.Faults = collectFaultRecords(prepared)
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(ctx, &rec)
		}
		return rec
	}

	// Switch loadgen to fault-phase traffic profile if specified.
	if inst.Load != nil && inst.Load.Fault != nil {
		if loadHandle != nil {
			e.revertLoadProfile(loadHandle, logEnv)
		}
		if lh, err := e.applyLoadProfile(ctx, logEnv, inv, rng, expID, "load-fault", *inst.Load.Fault, timeline.Fault.Duration+time.Minute); err == nil {
			loadHandle = lh
		}
	}

	// 4. Fault Window: Staggered Inject -> Verify -> Hold.
	logEnv.SetPhase("inject")
	faultStart := clk.Now()
	faultDeadline := faultStart.Add(timeline.Fault.Duration)

	injectFailed, aborted, notVerified, sideEffects := e.executeFaultWindow(ctx, logEnv, &rec, prepared, inst.EffectChecks, faultStart, faultDeadline)
	rec.SideEffects = append(rec.SideEffects, sideEffects...)

	// 5. Revert phase (always uses a fresh non-cancelled 30s timeout so SIGINT still cleans up).
	logEnv.SetPhase("revert")
	revertCtx, revertCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer revertCancel()

	revErr := e.revertPrepared(revertCtx, logEnv, prepared, inv, &rec)
	e.revertLoadProfile(loadHandle, logEnv)
	faultEnd := clk.Now()
	rec.Phases.Fault = &recorder.PhaseWindow{Start: faultStart, End: faultEnd}

	// Compute top-level timestamps from fault records.
	rec.Faults = collectFaultRecords(prepared)
	summarizeFaultTimes(&rec)

	if aborted {
		rec.Status = recorder.StatusAborted
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(revertCtx, &rec)
		}
		return rec
	}
	if injectFailed || revErr != nil {
		rec.Status = recorder.StatusInjectFailed
		if revErr != nil {
			rec.Error = revErr.Error()
		}
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(ctx, &rec)
		}
		return rec
	}

	// 6. Recovery phase.
	logEnv.SetPhase("recovery")
	recStart := clk.Now()
	if err := clk.Sleep(ctx, timeline.Recovery.Duration); err != nil {
		rec.Phases.Recovery = &recorder.PhaseWindow{Start: recStart, End: clk.Now()}
		rec.Status = recorder.StatusAborted
		rec.CommandsExecuted = logEnv.Audits()
		if e.rec != nil {
			_ = e.rec.ExperimentFinished(revertCtx, &rec)
		}
		return rec
	}
	rec.Phases.Recovery = &recorder.PhaseWindow{Start: recStart, End: clk.Now()}

	// 7. Post-experiment Steady-State Health Gate.
	postRes := e.gate.Check(ctx, logEnv, health.Config{
		Profile:       gateProf,
		StateDir:      inv.StateDir,
		CooldownCheck: inst.HealthGate.CooldownCheck,
		BaselineTempC: preRes.BaselineTempC,
	})
	rec.HealthGate.Post = &recorder.GateCheckResult{
		Passed: postRes.Passed,
		At:     postRes.At,
		Reason: postRes.Reason,
	}

	switch {
	case !postRes.Passed:
		rec.Status = recorder.StatusContaminated
		rec.Error = postRes.Reason
	case notVerified:
		rec.Status = recorder.StatusEffectNotVerified
	default:
		rec.Status = recorder.StatusCompleted
	}
	rec.CommandsExecuted = logEnv.Audits()
	if e.rec != nil {
		_ = e.rec.ExperimentFinished(ctx, &rec)
	}
	return rec
}

func (e *Engine) runDryRun(ctx context.Context, rec *recorder.Record, inst scenario.Instance, rng *rand.Rand) recorder.Record {
	inv := e.env.Inventory()
	clk := e.env.Clock()
	now := clk.Now()
	rec.RequestedAt = &now

	hostSet := make(map[string]struct{})
	for _, fs := range inst.Faults {
		plugin, ok := e.reg.Get(fs.Type)
		if !ok {
			rec.Status = recorder.StatusInjectFailed
			rec.Error = fmt.Sprintf("unknown fault type %q", fs.Type)
			return *rec
		}
		targets, err := inv.Resolve(inventory.SelectorFromSpec(fs.Target), rng)
		if err != nil {
			rec.Status = recorder.StatusInjectFailed
			rec.Error = err.Error()
			return *rec
		}
		var hosts []string
		for _, t := range targets {
			hostSet[t.Host] = struct{}{}
			hosts = append(hosts, t.Host)
			if err := plugin.Validate(fs.Params, t); err != nil {
				rec.Status = recorder.StatusInjectFailed
				rec.Error = err.Error()
				return *rec
			}
			actions, err := plugin.Plan(t, fs.Params)
			if err != nil {
				rec.Status = recorder.StatusInjectFailed
				rec.Error = err.Error()
				return *rec
			}
			for _, act := range actions {
				rec.CommandsExecuted = append(rec.CommandsExecuted, recorder.CommandAudit{
					At:     now,
					Phase:  "dry_run",
					Driver: act.Driver,
					Host:   act.Host,
					Argv:   act.Argv,
					Method: act.Method,
					URL:    act.URL,
				})
			}
		}
		rec.Faults = append(rec.Faults, recorder.FaultRecord{
			FaultID:     fs.ID,
			FaultType:   fs.Type,
			TargetHosts: uniqueSorted(hosts),
			Targets:     targets,
			Parameters:  fs.Params,
			RequestedAt: &now,
			Status:      recorder.StatusDryRun,
		})
	}
	rec.TargetHosts = mapKeysSorted(hostSet)
	rec.Status = recorder.StatusDryRun
	if e.rec != nil {
		_ = e.rec.ExperimentFinished(ctx, rec)
	}
	return *rec
}

func (e *Engine) prepareFaults(
	ctx context.Context,
	env fault.Env,
	inv *inventory.Inventory,
	rng *rand.Rand,
	expID string,
	specs []scenario.FaultSpec,
	reqTime time.Time,
	ttlWindow time.Duration,
) ([]*preparedFault, []string, error) {
	hostSet := make(map[string]struct{})
	prepared := make([]*preparedFault, 0, len(specs))

	for idx, fs := range specs {
		plugin, ok := e.reg.Get(fs.Type)
		if !ok {
			return prepared, mapKeysSorted(hostSet), fmt.Errorf("unknown fault type %q", fs.Type)
		}
		targets, err := inv.Resolve(inventory.SelectorFromSpec(fs.Target), rng)
		if err != nil {
			return prepared, mapKeysSorted(hostSet), err
		}

		pf := &preparedFault{
			spec:   fs,
			plugin: plugin,
			record: recorder.FaultRecord{
				FaultID:     fs.ID,
				FaultType:   fs.Type,
				Targets:     targets,
				Parameters:  fs.Params,
				RequestedAt: &reqTime,
				Status:      "planned",
			},
		}
		var faultHosts []string
		for tIdx, tgt := range targets {
			hostSet[tgt.Host] = struct{}{}
			faultHosts = append(faultHosts, tgt.Host)
			if err := plugin.Validate(fs.Params, tgt); err != nil {
				return prepared, mapKeysSorted(hostSet), fmt.Errorf("fault %s validate: %w", fs.ID, err)
			}
			h := &fault.Handle{
				ID:           fmt.Sprintf("%s-%d-%d-%s", sanitizeID(expID), idx, tIdx, fs.ID),
				RunID:        e.cfg.RunID,
				ExperimentID: expID,
				FaultID:      fs.ID,
				FaultType:    fs.Type,
				Target:       tgt,
				Params:       fs.Params,
				Phase:        fault.PhasePlanned,
				CreatedAt:    reqTime,
				Deadline:     reqTime.Add(ttlWindow),
			}
			if err := plugin.Capture(ctx, env, h); err != nil {
				return prepared, mapKeysSorted(hostSet), fmt.Errorf("fault %s capture (%s): %w", fs.ID, tgt.Name, err)
			}
			h.Phase = fault.PhaseCaptured
			if e.journal != nil {
				if err := e.journal.Begin(*h); err != nil {
					return prepared, mapKeysSorted(hostSet), fmt.Errorf("wal begin %s: %w", h.ID, err)
				}
			}
			ttlSpec := plugin.TTL(h)
			if !ttlSpec.Native && len(ttlSpec.Reaper) > 0 {
				if hostCfg, exists := inv.HostByName(tgt.Host); exists {
					isLocal := hostCfg.Connection.Driver == inventory.DriverLocal
					_, armErr := reaper.Arm(ctx, env.Exec(tgt.Host), hostCfg.Agent.Path, inv.StateDir, reaper.Lease{
						HandleID: h.ID,
						Host:     tgt.Host,
						Deadline: h.Deadline,
						Actions:  ttlSpec.Reaper,
					}, isLocal)
					if armErr != nil {
						log.Printf("warning: arm reaper for %s failed: %v", h.ID, armErr)
					}
				}
			}
			pf.handles = append(pf.handles, h)
		}
		pf.record.TargetHosts = uniqueSorted(faultHosts)
		prepared = append(prepared, pf)
	}
	return prepared, mapKeysSorted(hostSet), nil
}

func (e *Engine) executeFaultWindow(
	ctx context.Context,
	logEnv *fault.LoggingEnv,
	rec *recorder.Record,
	prepared []*preparedFault,
	effectChecks []scenario.EffectCheckSpec,
	faultStart, faultDeadline time.Time,
) (injectFailed bool, aborted bool, notVerified bool, sideEffects []recorder.SideEffect) {
	clk := logEnv.Clock()
	if len(prepared) == 0 {
		// SCN-00 baseline-only scenario: sleep for the fault window.
		if err := clk.Sleep(ctx, faultDeadline.Sub(faultStart)); err != nil {
			return false, true, false, nil
		}
		return false, false, false, nil
	}

	// Sort execution schedule by StartAfter offset while keeping original order in prepared.
	ordered := append([]*preparedFault(nil), prepared...)
	sort.SliceStable(ordered, func(i, j int) bool {
		return ordered[i].spec.StartAfter.Duration < ordered[j].spec.StartAfter.Duration
	})

	for _, pf := range ordered {
		targetAt := faultStart.Add(pf.spec.StartAfter.Duration)
		if now := clk.Now(); targetAt.After(now) {
			if !targetAt.Before(faultDeadline) {
				break
			}
			if err := clk.Sleep(ctx, targetAt.Sub(now)); err != nil {
				return false, true, notVerified, sideEffects
			}
		}

		if err := e.injectFaultGroup(ctx, logEnv, rec, pf); err != nil {
			if ctx.Err() != nil {
				return false, true, notVerified, sideEffects
			}
			pf.record.Status = recorder.StatusInjectFailed
			pf.record.Error = err.Error()
			return true, false, notVerified, sideEffects
		}

		logEnv.SetPhase("verify")
		ev, verified, vErr := e.verifyFaultGroup(ctx, logEnv, pf, faultDeadline)
		sideEffects = append(sideEffects, ev.SideEffects...)
		if len(ev.Metrics) > 0 {
			pf.record.Evidence = ev.Metrics
		}
		if ctx.Err() != nil {
			return false, true, notVerified, sideEffects
		}
		if !verified {
			notVerified = true
			pf.record.Status = recorder.StatusEffectNotVerified
			if vErr != nil {
				pf.record.Error = vErr.Error()
			}
		} else {
			pf.record.Status = recorder.StatusCompleted
		}
		logEnv.SetPhase("inject")
	}

	// Evaluate optional scenario-level effect_checks (e.g. SCN-06 gateway 503/504 probe).
	if len(effectChecks) > 0 {
		logEnv.SetPhase("verify")
		if ok, reason := e.runEffectChecks(ctx, logEnv, effectChecks, faultDeadline); !ok {
			if ctx.Err() != nil {
				return false, true, notVerified, sideEffects
			}
			notVerified = true
			if rec.Error == "" {
				rec.Error = reason
			}
		}
	}

	if rem := faultDeadline.Sub(clk.Now()); rem > 0 {
		if err := clk.Sleep(ctx, rem); err != nil {
			return false, true, notVerified, sideEffects
		}
	}
	return false, false, notVerified, sideEffects
}

func (e *Engine) injectFaultGroup(ctx context.Context, env fault.Env, rec *recorder.Record, pf *preparedFault) error {
	var wg sync.WaitGroup
	errs := make([]error, len(pf.handles))
	for i, h := range pf.handles {
		h.Phase = fault.PhaseInjecting
		if e.journal != nil {
			_ = e.journal.Update(*h)
		}
		wg.Add(1)
		go func(idx int, handle *fault.Handle) {
			defer wg.Done()
			errs[idx] = pf.plugin.Inject(ctx, env, handle)
		}(i, h)
	}
	wg.Wait()

	if err := errors.Join(errs...); err != nil {
		return err
	}
	now := env.Clock().Now()
	pf.record.InjectedAt = &now
	for _, h := range pf.handles {
		h.Phase = fault.PhaseInjected
		if e.journal != nil {
			_ = e.journal.Update(*h)
		}
	}
	if e.rec != nil {
		_ = e.rec.FaultInjected(ctx, rec, &pf.record)
	}
	return nil
}

func (e *Engine) verifyFaultGroup(ctx context.Context, env fault.Env, pf *preparedFault, faultDeadline time.Time) (fault.Evidence, bool, error) {
	clk := env.Clock()
	timeout := pf.spec.Verify.Timeout.Duration
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	interval := pf.spec.Verify.Interval.Duration
	if interval <= 0 {
		interval = 2 * time.Second
	}
	deadline := clk.Now().Add(timeout)
	if faultDeadline.Before(deadline) {
		deadline = faultDeadline
	}

	var combinedMetrics = make(map[string]any)
	var combinedEffects []recorder.SideEffect
	var lastErr error

	checkAll := func() bool {
		allOK := true
		for _, h := range pf.handles {
			ev, err := pf.plugin.Verify(ctx, env, h)
			if err != nil {
				allOK = false
				lastErr = err
				continue
			}
			for k, v := range ev.Metrics {
				combinedMetrics[k] = v
			}
			combinedEffects = append(combinedEffects, ev.SideEffects...)
		}
		return allOK
	}

	if checkAll() {
		now := clk.Now()
		pf.record.EffectVerifiedAt = &now
		return fault.Evidence{Metrics: combinedMetrics, SideEffects: combinedEffects}, true, nil
	}

	tk := clk.NewTicker(interval)
	defer tk.Stop()
	for clk.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return fault.Evidence{}, false, ctx.Err()
		case <-tk.C():
			if checkAll() {
				now := clk.Now()
				pf.record.EffectVerifiedAt = &now
				return fault.Evidence{Metrics: combinedMetrics, SideEffects: combinedEffects}, true, nil
			}
		}
	}
	return fault.Evidence{Metrics: combinedMetrics, SideEffects: combinedEffects}, false, lastErr
}

func (e *Engine) runEffectChecks(ctx context.Context, env fault.Env, checks []scenario.EffectCheckSpec, faultDeadline time.Time) (bool, string) {
	inv := env.Inventory()
	clk := env.Clock()
	deadline := clk.Now().Add(20 * time.Second)
	if !faultDeadline.IsZero() && faultDeadline.Before(deadline) {
		deadline = faultDeadline
	}

	evaluateOnce := func() (bool, string) {
		for _, chk := range checks {
			if chk.Type != "http_probe" {
				continue
			}
			targets, err := inv.Resolve(inventory.SelectorFromSpec(chk.Target), nil)
			if err != nil || len(targets) == 0 {
				return false, fmt.Sprintf("effect_check resolve failed: %v", err)
			}
			endpoint := targets[0].Endpoints[chk.Endpoint]
			if endpoint == "" {
				return false, fmt.Sprintf("target %s missing endpoint %q", targets[0].Name, chk.Endpoint)
			}
			stats, err := health.RunHTTPProbe(ctx, env, targets[0].Host, endpoint, chk.Samples)
			if err != nil {
				return false, fmt.Sprintf("effect_check http_probe failed: %v", err)
			}
			if minRatio, ok := fault.ParamFloat(chk.Expect, "error_ratio_gte", 0); ok && stats.ErrorRatio < minRatio {
				return false, fmt.Sprintf("effect_check error_ratio=%.2f < expected %.2f", stats.ErrorRatio, minRatio)
			}
		}
		return true, ""
	}

	if ok, reason := evaluateOnce(); ok {
		return true, ""
	} else if !clk.Now().Before(deadline) {
		return false, reason
	}

	tk := clk.NewTicker(2 * time.Second)
	defer tk.Stop()
	var lastReason string
	for clk.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return false, ctx.Err().Error()
		case <-tk.C():
			ok, reason := evaluateOnce()
			if ok {
				return true, ""
			}
			lastReason = reason
		}
	}
	if lastReason == "" {
		lastReason = "effect_check timed out"
	}
	return false, lastReason
}

func (e *Engine) revertPrepared(ctx context.Context, env fault.Env, prepared []*preparedFault, inv *inventory.Inventory, rec *recorder.Record) error {
	clk := env.Clock()
	var errs []error
	for i := len(prepared) - 1; i >= 0; i-- {
		pf := prepared[i]
		for j := len(pf.handles) - 1; j >= 0; j-- {
			h := pf.handles[j]
			h.Phase = fault.PhaseReverting
			if e.journal != nil {
				_ = e.journal.Update(*h)
			}
			revErr := pf.plugin.Revert(ctx, env, h)
			outcome := journal.OutcomeReverted
			if revErr != nil {
				outcome = journal.OutcomeRevertFailed
				errs = append(errs, revErr)
			}
			if hostCfg, exists := inv.HostByName(h.Target.Host); exists {
				isLocal := hostCfg.Connection.Driver == inventory.DriverLocal
				_ = reaper.Disarm(ctx, env.Exec(h.Target.Host), inv.StateDir, h.ID, isLocal)
			}
			if e.journal != nil {
				_ = e.journal.End(h.ID, outcome)
			}
			h.Phase = fault.PhaseReverted
		}
		now := clk.Now()
		pf.record.RevertedAt = &now
		if rec != nil && pf.record.InjectedAt != nil && e.rec != nil {
			_ = e.rec.FaultReverted(ctx, rec, &pf.record)
		}
	}
	return errors.Join(errs...)
}

func (e *Engine) applyLoadProfile(
	ctx context.Context,
	env fault.Env,
	inv *inventory.Inventory,
	rng *rand.Rand,
	expID, id string,
	spec scenario.LoadProfileSpec,
	ttl time.Duration,
) (*fault.Handle, error) {
	plugin, ok := e.reg.Get("load_profile")
	if !ok {
		return nil, errors.New("load_profile fault not registered")
	}
	targets, err := inv.Resolve(inventory.Selector{
		Kind:        inventory.KindContainer,
		MatchLabels: map[string]string{"role": "loadgen"},
	}, rng)
	if err != nil || len(targets) == 0 {
		return nil, err
	}
	periodSec := spec.Period.Duration.Seconds()
	if periodSec <= 0 && (spec.Shape == "sine" || spec.Shape == "spike") {
		periodSec = 60
	}
	h := &fault.Handle{
		ID:           fmt.Sprintf("%s-%s", sanitizeID(expID), id),
		RunID:        e.cfg.RunID,
		ExperimentID: expID,
		FaultID:      id,
		FaultType:    "load_profile",
		Target:       targets[0],
		Params: map[string]any{
			"shape":         spec.Shape,
			"base_rps":      spec.BaseRPS,
			"amplitude_rps": spec.AmplitudeRPS,
			"period_sec":    periodSec,
			"concurrency":   spec.Concurrency,
			"fail_rate":     spec.FailRate,
			"ping_ratio":    spec.PingRatio,
			"seed":          spec.Seed,
		},
		CreatedAt: env.Clock().Now(),
		Deadline:  env.Clock().Now().Add(ttl),
	}
	if err := plugin.Capture(ctx, env, h); err != nil {
		return nil, err
	}
	if err := plugin.Inject(ctx, env, h); err != nil {
		return nil, err
	}
	return h, nil
}

func (e *Engine) revertLoadProfile(h *fault.Handle, env fault.Env) {
	if h == nil {
		return
	}
	if plugin, ok := e.reg.Get("load_profile"); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = plugin.Revert(ctx, env, h)
	}
}

func (e *Engine) resolveHealthProfile(ref scenario.HealthGateSpec) health.Profile {
	prof := health.DefaultProfile(e.cfg.Mode)
	if ref.Profile != "" && e.cfg.HealthProfiles != nil {
		if p, ok := e.cfg.HealthProfiles[ref.Profile]; ok {
			prof = p
		}
	} else if p, ok := e.cfg.HealthProfiles["default"]; ok {
		prof = p
	}
	if ref.Timeout.Duration > 0 {
		prof.Timeout = ref.Timeout
	}
	if ref.Interval.Duration > 0 {
		prof.Interval = ref.Interval
	}
	if ref.Consecutive > 0 {
		prof.Consecutive = ref.Consecutive
	}
	if ref.MaxTempAboveBaselineC > 0 {
		prof.MaxTempAboveBaselineC = ref.MaxTempAboveBaselineC
	}
	return prof
}

func (e *Engine) failRecord(ctx context.Context, expID string, item ScheduledItem, status string, err error) recorder.Record {
	inv := e.env.Inventory()
	rec := recorder.Record{
		SchemaVersion:   recorder.SchemaVersion,
		RunID:           e.cfg.RunID,
		ExperimentID:    expID,
		ScenarioID:      item.Instance.ScenarioID,
		Variant:         item.Instance.VariantID,
		RepeatIndex:     item.RepeatIndex,
		Mode:            e.cfg.Mode,
		Seed:            e.cfg.Seed,
		Inventory:       inv.Metadata.Name,
		InventorySHA256: inv.SHA256,
		FaultType:       primaryFaultType(item.Instance.Faults),
		Status:          status,
		Error:           err.Error(),
		Runner:          e.cfg.RunnerMeta,
	}
	if e.rec != nil {
		_ = e.rec.ExperimentFinished(ctx, &rec)
	}
	return rec
}

func resolveGroundTruthEntities(inv *inventory.Inventory, gt scenario.GroundTruthSpec, rng *rand.Rand, rec *recorder.Record) {
	if gt.RootCause != nil {
		if matches, err := inv.Resolve(inventory.SelectorFromSpec(*gt.RootCause), rng); err == nil && len(matches) > 0 {
			m := matches[0]
			rec.RootCauseEntity = &recorder.EntityRef{
				Kind:    m.Kind,
				Service: m.Name,
				Host:    m.Host,
				NodeID:  m.NodeID,
				Name:    m.Name,
			}
		}
	}
	for _, aff := range gt.Affected {
		if matches, err := inv.Resolve(inventory.SelectorFromSpec(aff), rng); err == nil {
			for _, m := range matches {
				rec.AffectedEntities = append(rec.AffectedEntities, recorder.EntityRef{
					Kind:    m.Kind,
					Service: m.Name,
					Host:    m.Host,
					NodeID:  m.NodeID,
					Name:    m.Name,
				})
			}
		}
	}
}

func collectFaultRecords(prepared []*preparedFault) []recorder.FaultRecord {
	out := make([]recorder.FaultRecord, 0, len(prepared))
	for _, pf := range prepared {
		out = append(out, pf.record)
	}
	return out
}

func collectTargetNodeIDs(prepared []*preparedFault) []string {
	set := make(map[string]struct{})
	for _, pf := range prepared {
		for _, t := range pf.record.Targets {
			if t.NodeID != "" {
				set[t.NodeID] = struct{}{}
			}
		}
	}
	return mapKeysSorted(set)
}

func summarizeFaultTimes(rec *recorder.Record) {
	for i := range rec.Faults {
		f := &rec.Faults[i]
		if f.InjectedAt != nil && (rec.InjectedAt == nil || f.InjectedAt.Before(*rec.InjectedAt)) {
			t := *f.InjectedAt
			rec.InjectedAt = &t
		}
		if f.EffectVerifiedAt != nil && (rec.EffectVerifiedAt == nil || f.EffectVerifiedAt.Before(*rec.EffectVerifiedAt)) {
			t := *f.EffectVerifiedAt
			rec.EffectVerifiedAt = &t
		}
		if f.RevertedAt != nil && (rec.RevertedAt == nil || f.RevertedAt.After(*rec.RevertedAt)) {
			t := *f.RevertedAt
			rec.RevertedAt = &t
		}
	}
}

func primaryFaultType(faults []scenario.FaultSpec) string {
	if len(faults) == 0 {
		return "none"
	}
	return faults[0].Type
}

func sanitizeID(s string) string {
	r := ""
	for _, ch := range s {
		if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' {
			r += string(ch)
		} else {
			r += "-"
		}
	}
	return r
}

func uniqueSorted(in []string) []string {
	set := make(map[string]struct{}, len(in))
	for _, s := range in {
		if s != "" {
			set[s] = struct{}{}
		}
	}
	return mapKeysSorted(set)
}

func nonEmptySlice(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func mapKeysSorted(m map[string]struct{}) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func errMsg(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
