package engine

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault/faults"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/health"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/journal"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

type testHarness struct {
	clk   *clock.Fake
	fexec map[string]*fake.Exec
	fdk   map[string]*fake.Docker
	fhttp *fake.HTTP
	inv   *inventory.Inventory
	jrn   *journal.FileJournal
	rec   *recorder.JSONLRecorder
	env   fault.Env

	mu      sync.Mutex
	toxics  map[string]map[string]any
	latency bool
	healthy bool
}

func newTestHarness(t *testing.T, cluster bool) *testHarness {
	t.Helper()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	fhttp := fake.NewHTTP()

	stateDir := t.TempDir()
	jrn, err := journal.Open(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = jrn.Close() })

	rec, err := recorder.NewJSONLRecorder(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rec.Close() })

	h := &testHarness{
		clk:     clk,
		fexec:   make(map[string]*fake.Exec),
		fdk:     make(map[string]*fake.Docker),
		fhttp:   fhttp,
		jrn:     jrn,
		rec:     rec,
		toxics:  make(map[string]map[string]any),
		healthy: true,
	}

	hosts := []string{"local"}
	if cluster {
		hosts = []string{"ubuntu-vm", "dc-node-02"}
	}

	var invHosts []inventory.Host
	var invContainers []inventory.Container
	var invServices []inventory.Service
	execMap := make(map[string]driver.Exec)
	dkMap := make(map[string]driver.Docker)

	for _, hostName := range hosts {
		fe := fake.NewExec("linux")
		fd := fake.NewDocker()
		fd.AddContainer("cid-w-"+hostName, "edge-worker", driver.HostResources{Memory: 96 * 1024 * 1024})
		fd.AddContainer("cid-g-"+hostName, "edge-gateway", driver.HostResources{Memory: 48 * 1024 * 1024})
		h.fexec[hostName] = fe
		h.fdk[hostName] = fd
		execMap[hostName] = fe
		dkMap[hostName] = fd

		invHosts = append(invHosts, inventory.Host{
			Name:       hostName,
			Connection: inventory.ConnectionConfig{Driver: inventory.DriverLocal},
			Labels:     inventory.Labels{Values: map[string]string{"role": "host", "os": "linux"}},
		})
		invContainers = append(invContainers,
			inventory.Container{
				Name: "edge-worker-" + hostName, Host: hostName,
				Resolve:   inventory.ResolveSpec{ContainerName: "edge-worker"},
				Labels:    inventory.Labels{Values: map[string]string{"role": "worker", "app": "edge-probe"}},
				Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
				Network:   &inventory.NetworkRef{Proxy: "toxiproxy-" + hostName, ProxyName: "edge-worker"},
			},
			inventory.Container{
				Name: "edge-gateway-" + hostName, Host: hostName,
				Resolve:   inventory.ResolveSpec{ContainerName: "edge-gateway"},
				Labels:    inventory.Labels{Values: map[string]string{"role": "gateway", "app": "edge-probe"}},
				Endpoints: map[string]string{"health": "http://127.0.0.1:18080/healthz", "ping": "http://127.0.0.1:18080/api/ping"},
			},
		)
		invServices = append(invServices, inventory.Service{
			Name: "toxiproxy-" + hostName, Host: hostName,
			Labels:    inventory.Labels{Values: map[string]string{"role": "netproxy"}},
			Endpoints: map[string]string{"api": "http://127.0.0.1:18474"},
		})

		hn := hostName
		fhttp.Register(hn+"|127.0.0.1:19091", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			defer h.mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/chaos/state":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"latency":     map[string]any{"active": h.latency, "delay_ms": 1500},
					"memory_leak": map[string]any{"active": false},
					"disk":        map[string]any{"active": false},
				})
			case r.Method == http.MethodPost && r.URL.Path == "/chaos/latency":
				h.latency = true
				w.WriteHeader(http.StatusAccepted)
			case r.Method == http.MethodDelete && r.URL.Path == "/chaos/latency":
				h.latency = false
				w.WriteHeader(http.StatusOK)
			}
		}))
		fhttp.Register(hn+"|127.0.0.1:18080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			ok := h.healthy
			h.mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		fhttp.Register(hn+"|127.0.0.1:18474", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			h.mu.Lock()
			defer h.mu.Unlock()
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/proxies":
				var list []map[string]any
				for _, tx := range h.toxics {
					list = append(list, tx)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"edge-worker": map[string]any{"toxics": list}})
			case r.Method == http.MethodPost && r.URL.Path == "/proxies/edge-worker/toxics":
				var tx map[string]any
				_ = json.NewDecoder(r.Body).Decode(&tx)
				h.toxics[tx["name"].(string)] = tx
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodGet && r.URL.Path == "/proxies/edge-worker/toxics":
				var list []map[string]any
				for _, tx := range h.toxics {
					list = append(list, tx)
				}
				_ = json.NewEncoder(w).Encode(list)
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/proxies/edge-worker/toxics/"):
				name := strings.TrimPrefix(r.URL.Path, "/proxies/edge-worker/toxics/")
				delete(h.toxics, name)
				w.WriteHeader(http.StatusNoContent)
			}
		}))
	}

	h.inv = &inventory.Inventory{
		Metadata:   inventory.Metadata{Name: "test-inv"},
		StateDir:   stateDir,
		Hosts:      invHosts,
		Containers: invContainers,
		Services:   invServices,
	}
	h.env = &fault.StaticEnv{
		Execs:      execMap,
		Dockers:    dkMap,
		HTTPClient: fhttp,
		Inv:        h.inv,
		Clk:        clk,
	}
	return h
}

func advanceClockUntilDone(clk *clock.Fake, step time.Duration, done <-chan []recorder.Record) []recorder.Record {
	for {
		select {
		case res := <-done:
			return res
		default:
			clk.Advance(step)
			time.Sleep(time.Millisecond)
		}
	}
}

func fastGateProfiles() map[string]health.Profile {
	return map[string]health.Profile{
		"default": {
			Timeout:     scenario.Duration{Duration: 15 * time.Second},
			Interval:    scenario.Duration{Duration: 2 * time.Second},
			Consecutive: 2,
			PingSamples: 3,
		},
	}
}

func baseTestScenario(faults []scenario.FaultSpec) scenario.Scenario {
	return scenario.Scenario{
		APIVersion: scenario.ExpectedAPIVersion,
		Kind:       scenario.ExpectedKind,
		Metadata:   scenario.Metadata{ID: "SCN-TEST", Name: "Test"},
		Timeline: scenario.TimelineConfig{
			Full:     scenario.PhaseDurations{Baseline: scenario.Duration{Duration: time.Minute}, Fault: scenario.Duration{Duration: time.Minute}, Recovery: scenario.Duration{Duration: time.Minute}},
			FastDemo: scenario.PhaseDurations{Baseline: scenario.Duration{Duration: 10 * time.Second}, Fault: scenario.Duration{Duration: 20 * time.Second}, Recovery: scenario.Duration{Duration: 10 * time.Second}},
		},
		Faults: faults,
		GroundTruth: scenario.GroundTruthSpec{
			RootCause:        &scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
			Affected:         []scenario.TargetSpec{{Kind: "container", MatchLabels: scenario.LabelMap{"role": "gateway"}}},
			ExpectedSymptoms: []string{"latency_high"},
			RemediableBy:     []string{"restart_worker"},
		},
	}
}

func TestEngineCompletedClusterFanOutAndMonotonicTimestamps(t *testing.T) {
	h := newTestHarness(t, true)
	sc := baseTestScenario([]scenario.FaultSpec{
		{
			ID:     "lat",
			Type:   "worker_latency",
			Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}, Pick: "all"},
			Params: map[string]any{"delay_ms": 1500, "jitter_ms": 100},
			Verify: scenario.VerifySpec{Timeout: scenario.Duration{Duration: 6 * time.Second}, Interval: scenario.Duration{Duration: time.Second}},
		},
	})
	items, err := Schedule([]scenario.Scenario{sc}, nil, 1, 42, false)
	if err != nil {
		t.Fatal(err)
	}

	eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
		RunID:          "run-1",
		Mode:           scenario.ModeFastDemo,
		Seed:           42,
		HealthProfiles: fastGateProfiles(),
	})

	done := make(chan []recorder.Record, 1)
	go func() {
		recs, _ := eng.Run(context.Background(), items)
		done <- recs
	}()

	recs := advanceClockUntilDone(h.clk, time.Second, done)
	if len(recs) != 1 || recs[0].Status != recorder.StatusCompleted {
		t.Fatalf("expected StatusCompleted, got %+v", recs)
	}
	r := recs[0]
	if len(r.TargetHosts) != 2 || r.TargetHosts[0] != "dc-node-02" || r.TargetHosts[1] != "ubuntu-vm" {
		t.Fatalf("expected cluster fan-out hosts [dc-node-02 ubuntu-vm], got %v", r.TargetHosts)
	}
	if r.RequestedAt == nil || r.InjectedAt == nil || r.EffectVerifiedAt == nil || r.RevertedAt == nil {
		t.Fatalf("missing timestamps on record: %+v", r)
	}
	if r.InjectedAt.Before(*r.RequestedAt) || r.EffectVerifiedAt.Before(*r.InjectedAt) || r.RevertedAt.Before(*r.EffectVerifiedAt) {
		t.Fatalf("timestamps not monotonic: req=%s inj=%s ver=%s rev=%s",
			r.RequestedAt, r.InjectedAt, r.EffectVerifiedAt, r.RevertedAt)
	}
	if pending, _ := h.jrn.Pending(); len(pending) != 0 {
		t.Fatalf("expected WAL clean after run, pending=%d", len(pending))
	}
}

func TestEngineDryRunZeroSideEffects(t *testing.T) {
	h := newTestHarness(t, false)
	sc := baseTestScenario([]scenario.FaultSpec{
		{
			ID:     "cpu",
			Type:   "container_cpu_throttle",
			Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
			Params: map[string]any{"cpus": 0.15},
		},
	})
	items, _ := Schedule([]scenario.Scenario{sc}, nil, 1, 1, false)
	eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
		RunID:  "run-dry",
		Mode:   scenario.ModeFastDemo,
		DryRun: true,
	})
	recs, err := eng.Run(context.Background(), items)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].Status != recorder.StatusDryRun {
		t.Fatalf("expected StatusDryRun, got %+v", recs)
	}
	if h.fdk["local"].CallCount() != 0 || h.fhttp.CallCount() != 0 || h.fexec["local"].CallCount() != 0 {
		t.Fatalf("dry-run performed driver calls")
	}
}

func TestEngineStatusesSkippedEffectNotVerifiedInjectFailedAbortedContaminatedAndRecover(t *testing.T) {
	t.Run("SkippedUnhealthy", func(t *testing.T) {
		h := newTestHarness(t, false)
		h.healthy = false
		items, _ := Schedule([]scenario.Scenario{baseTestScenario(nil)}, nil, 1, 1, false)
		eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
			RunID: "run-skip", Mode: scenario.ModeFastDemo, HealthProfiles: fastGateProfiles(),
		})
		done := make(chan []recorder.Record, 1)
		go func() { r, _ := eng.Run(context.Background(), items); done <- r }()
		recs := advanceClockUntilDone(h.clk, 2*time.Second, done)
		if recs[0].Status != recorder.StatusSkippedUnhealthy {
			t.Fatalf("got %s, want skipped_unhealthy", recs[0].Status)
		}
	})

	t.Run("EffectNotVerified", func(t *testing.T) {
		h := newTestHarness(t, false)
		// Cpu throttle with 0 workload never triggers nr_throttled increment -> verify times out.
		sc := baseTestScenario([]scenario.FaultSpec{
			{
				ID:     "cpu",
				Type:   "container_cpu_throttle",
				Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
				Params: map[string]any{"cpus": 0.15},
				Verify: scenario.VerifySpec{Timeout: scenario.Duration{Duration: 4 * time.Second}, Interval: scenario.Duration{Duration: time.Second}},
			},
		})
		// Override FakeDocker ExecIn so nr_throttled stays 0.
		h.fdk["local"].InjectErrorOn["exec_in"] = errors.New("no cgroup stat")
		items, _ := Schedule([]scenario.Scenario{sc}, nil, 1, 1, false)
		eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
			RunID: "run-nv", Mode: scenario.ModeFastDemo, HealthProfiles: fastGateProfiles(),
		})
		done := make(chan []recorder.Record, 1)
		go func() { r, _ := eng.Run(context.Background(), items); done <- r }()
		recs := advanceClockUntilDone(h.clk, time.Second, done)
		if recs[0].Status != recorder.StatusEffectNotVerified {
			t.Fatalf("got %s, want effect_not_verified", recs[0].Status)
		}
		info, _ := h.fdk["local"].Inspect(context.Background(), "cid-w-local")
		if info.HostConfig.NanoCPUs != 0 {
			t.Fatalf("expected CPU limit reverted even on effect_not_verified")
		}
	})

	t.Run("InjectFailed", func(t *testing.T) {
		h := newTestHarness(t, false)
		h.fdk["local"].InjectErrorOn["update"] = errors.New("update failed")
		sc := baseTestScenario([]scenario.FaultSpec{
			{
				ID:     "cpu",
				Type:   "container_cpu_throttle",
				Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
				Params: map[string]any{"cpus": 0.15},
			},
		})
		items, _ := Schedule([]scenario.Scenario{sc}, nil, 1, 1, false)
		eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
			RunID: "run-infail", Mode: scenario.ModeFastDemo, HealthProfiles: fastGateProfiles(),
		})
		done := make(chan []recorder.Record, 1)
		go func() { r, _ := eng.Run(context.Background(), items); done <- r }()
		recs := advanceClockUntilDone(h.clk, time.Second, done)
		if recs[0].Status != recorder.StatusInjectFailed {
			t.Fatalf("got %s, want inject_failed", recs[0].Status)
		}
	})

	t.Run("AbortedOnCancelRevertsCleanly", func(t *testing.T) {
		h := newTestHarness(t, false)
		sc := baseTestScenario([]scenario.FaultSpec{
			{
				ID:     "lat",
				Type:   "worker_latency",
				Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
				Params: map[string]any{"delay_ms": 1500},
			},
		})
		items, _ := Schedule([]scenario.Scenario{sc}, nil, 1, 1, false)
		eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
			RunID: "run-abort", Mode: scenario.ModeFastDemo, HealthProfiles: fastGateProfiles(),
		})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan []recorder.Record, 1)
		go func() { r, _ := eng.Run(ctx, items); done <- r }()

		// Advance until worker_latency becomes active (mid-hold), then cancel ctx.
		for {
			h.clk.Advance(time.Second)
			time.Sleep(time.Millisecond)
			h.mu.Lock()
			lat := h.latency
			h.mu.Unlock()
			if lat {
				cancel()
				break
			}
		}
		recs := <-done
		if recs[0].Status != recorder.StatusAborted {
			t.Fatalf("got %s, want aborted", recs[0].Status)
		}
		h.mu.Lock()
		stillLat := h.latency
		h.mu.Unlock()
		if stillLat {
			t.Fatal("aborted run left worker latency active")
		}
	})

	t.Run("ReconcileRevertsLingeringWAL", func(t *testing.T) {
		h := newTestHarness(t, false)
		// Simulate lingering container CPU quota from a crashed run.
		quota := int64(15000)
		period := int64(100000)
		_ = h.fdk["local"].Update(context.Background(), "cid-w-local", driver.UpdateResources{CPUQuota: &quota, CPUPeriod: &period})
		_ = h.jrn.Begin(fault.Handle{
			ID:           "crashed-h1",
			ExperimentID: "run-old/SCN-01/container-throttle/r0",
			FaultID:      "throttle",
			FaultType:    "container_cpu_throttle",
			Target:       inventory.TargetRef{Kind: inventory.KindContainer, Name: "edge-worker-local", Host: "local", ContainerID: "cid-w-local"},
			State:        json.RawMessage(`{"container_id":"cid-w-local","orig_host_config":{"NanoCpus":0,"CpuQuota":0}}`),
			Phase:        fault.PhaseInjected,
			CreatedAt:    h.clk.Now(),
		})

		eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
			RunID: "run-rec", Mode: scenario.ModeFastDemo,
		})
		recs, err := eng.Reconcile(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(recs) != 1 || recs[0].Status != recorder.StatusRevertedByRecover {
			t.Fatalf("expected 1 reverted_by_recover record, got %+v", recs)
		}
		info, _ := h.fdk["local"].Inspect(context.Background(), "cid-w-local")
		if info.HostConfig.NanoCPUs != 0 || info.HostConfig.CPUQuota > 0 {
			t.Fatalf("reconcile did not restore unlimited CPU: NanoCPUs=%d CPUQuota=%d", info.HostConfig.NanoCPUs, info.HostConfig.CPUQuota)
		}
	})
}

func TestSchedulerSeedShuffleDeterminism(t *testing.T) {
	scs := []scenario.Scenario{
		baseTestScenario(nil),
		baseTestScenario(nil),
		baseTestScenario(nil),
	}
	scs[0].Metadata.ID = "SCN-00"
	scs[1].Metadata.ID = "SCN-01"
	scs[2].Metadata.ID = "SCN-02"

	a, err := Schedule(scs, []string{"all"}, 2, 99, true)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Schedule(scs, []string{"all"}, 2, 99, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 6 {
		t.Fatalf("expected 6 scheduled items, got %d", len(a))
	}
	for i := range a {
		if a[i].Key() != b[i].Key() {
			t.Fatalf("shuffle with same seed differed at %d: %s vs %s", i, a[i].Key(), b[i].Key())
		}
	}
}

func TestEngineEffectChecksPollsUntilSuccess(t *testing.T) {
	h := newTestHarness(t, false)
	var pingCalls atomic.Int64
	h.fhttp.Register("local|127.0.0.1:18080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.mu.Lock()
		lat := h.latency
		h.mu.Unlock()
		if r.URL.Path == "/api/ping" && lat {
			// Succeed on initial poll batch, fail with 503 on subsequent poll once pool saturates.
			if pingCalls.Add(1) > 5 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		}
		w.WriteHeader(http.StatusOK)
	}))

	sc := baseTestScenario([]scenario.FaultSpec{
		{
			ID:     "slow",
			Type:   "worker_latency",
			Target: scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "worker"}},
			Params: map[string]any{"delay_ms": 1500},
		},
	})
	sc.EffectChecks = []scenario.EffectCheckSpec{
		{
			Type:     "http_probe",
			Target:   scenario.TargetSpec{Kind: "container", MatchLabels: scenario.LabelMap{"role": "gateway"}},
			Endpoint: "ping",
			Samples:  5,
			Expect:   map[string]any{"error_ratio_gte": 0.5},
		},
	}

	items, _ := Schedule([]scenario.Scenario{sc}, nil, 1, 1, false)
	eng := New(h.env, faults.NewDefaultRegistry(), h.jrn, h.rec, health.NewGate(), Config{
		RunID: "run-poll", Mode: scenario.ModeFastDemo, HealthProfiles: fastGateProfiles(),
	})

	done := make(chan []recorder.Record, 1)
	go func() { r, _ := eng.Run(context.Background(), items); done <- r }()
	recs := advanceClockUntilDone(h.clk, time.Second, done)
	if len(recs) != 1 || recs[0].Status != recorder.StatusCompleted {
		t.Fatalf("expected StatusCompleted after effect_check polling, got %+v", recs)
	}
}
