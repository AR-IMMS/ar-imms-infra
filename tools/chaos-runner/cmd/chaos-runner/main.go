package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	mathrand "math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/agent/stress"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/engine"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault/faults"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/health"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/journal"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/reaper"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

var (
	version = "dev"
	gitSHA  = "unknown"
)

func main() {
	if err := execute(os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "chaos-runner: %v\n", err)
		os.Exit(1)
	}
}

func execute(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return errors.New("subcommand required")
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "run":
		return cmdRun(rest, false, stdout, stderr)
	case "plan":
		return cmdRun(rest, true, stdout, stderr)
	case "recover":
		return cmdRecover(rest, stdout, stderr)
	case "validate":
		return cmdValidate(rest, stdout, stderr)
	case "inventory":
		return cmdInventory(rest, stdout, stderr)
	case "faults":
		return cmdFaults(stdout)
	case "stress":
		return cmdStress(rest, stderr)
	case "reaper":
		return cmdReaper(rest, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", sub)
	}
}

func printUsage(w io.Writer) {
	fmt.Fprintln(w, `Usage: chaos-runner <subcommand> [flags]

Subcommands:
  run        Execute chaos scenarios against an inventory
  plan       Dry-run scenarios and print planned targets/commands
  recover    Revert any pending faults recorded in the WAL
  validate   Validate inventory, scenarios, and target selectors
  inventory  Inspect and resolve inventory selectors (inventory resolve)
  faults     List registered fault plugins and their scope (infra vs app_hook)
  stress     Target-side stress agent (stress cpu|thermal)
  reaper     Target-side dead-man lease reaper (reaper --lease <file>)`)
}

func cmdRun(args []string, forceDryRun bool, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)

	invPath := fs.String("inventory", "inventory.single-host.yaml", "path to inventory YAML")
	scenariosDir := fs.String("scenarios-dir", "scenarios", "directory containing SCN-*.yaml")
	scenariosFlag := fs.String("scenarios", "all", "comma-separated scenario IDs or 'all'")
	mode := fs.String("mode", scenario.ModeFastDemo, "timeline mode: full or fast-demo")
	repeat := fs.Int("repeat", 1, "number of repeats per scenario")
	seed := fs.Int64("seed", 42, "RNG seed for shuffling and pick selectors")
	shuffle := fs.Bool("shuffle", false, "shuffle scenario execution order")
	dryRun := fs.Bool("dry-run", false, "plan without mutating targets")
	outDir := fs.String("out", "runs", "output directory for run artifacts")
	healthPath := fs.String("health-profiles", "health/profiles.yaml", "path to health gate profiles YAML")
	grafanaURL := fs.String("grafana-url", os.Getenv("GRAFANA_URL"), "Grafana base URL for annotations")
	grafanaToken := fs.String("grafana-token", os.Getenv("GRAFANA_TOKEN"), "Grafana Bearer token or user:pass")
	promURL := fs.String("prometheus-url", os.Getenv("PROMETHEUS_URL"), "Prometheus base URL for thermal/metric checks")
	noAutoRecover := fs.Bool("no-auto-recover", false, "skip automatic pre-run WAL reconciliation")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if forceDryRun {
		*dryRun = true
	}

	inv, err := inventory.LoadFile(*invPath)
	if err != nil {
		return err
	}
	reg := faults.NewDefaultRegistry()
	allScenarios, err := scenario.LoadDir(*scenariosDir, reg.KnownTypes())
	if err != nil {
		return err
	}
	items, err := engine.Schedule(allScenarios, splitCSV(*scenariosFlag), *repeat, *seed, *shuffle)
	if err != nil {
		return err
	}

	healthProfiles, err := loadOptionalProfiles(*healthPath)
	if err != nil {
		return err
	}

	env, cleanup, err := buildEnv(inv, *promURL)
	if err != nil {
		return err
	}
	defer cleanup()

	runID := generateRunID()
	meta := runnerMeta()

	var jrn journal.Journal
	if !*dryRun {
		fj, err := journal.Open(inv.StateDir)
		if err != nil {
			return err
		}
		defer fj.Close()
		jrn = fj
	}

	var sinks []recorder.Recorder
	sinks = append(sinks, recorder.ConsoleRecorder{})

	var jsonlRec *recorder.JSONLRecorder
	if !*dryRun && strings.TrimSpace(*outDir) != "" {
		runDir := filepath.Join(*outDir, runID)
		jr, err := recorder.NewJSONLRecorder(runDir)
		if err != nil {
			return err
		}
		defer jr.Close()
		jsonlRec = jr

		planned := make([]string, 0, len(items))
		for _, it := range items {
			planned = append(planned, it.Key())
		}
		_ = jr.WriteManifest(recorder.RunManifest{
			SchemaVersion:   recorder.SchemaVersion,
			RunID:           runID,
			StartedAt:       time.Now().UTC(),
			Mode:            *mode,
			Seed:            *seed,
			Shuffle:         *shuffle,
			Repeat:          *repeat,
			DryRun:          *dryRun,
			Inventory:       inv.Metadata.Name,
			InventorySHA256: inv.SHA256,
			PlannedOrder:    planned,
			Runner:          meta,
		})
		sinks = append(sinks, jr)
	}
	if !*dryRun && strings.TrimSpace(*grafanaURL) != "" {
		sinks = append(sinks, recorder.NewGrafanaRecorder(*grafanaURL, *grafanaToken, nil))
	}
	multiRec := recorder.NewMultiRecorder(sinks...)

	ctx, stop := twoStageSignalContext()
	defer stop()

	eng := engine.New(env, reg, jrn, multiRec, health.NewGate(), engine.Config{
		RunID:          runID,
		Mode:           *mode,
		Seed:           *seed,
		Shuffle:        *shuffle,
		Repeat:         *repeat,
		DryRun:         *dryRun,
		NoAutoRecover:  *noAutoRecover,
		RunnerMeta:     meta,
		HealthProfiles: healthProfiles,
	})

	records, err := eng.Run(ctx, items)
	if err != nil {
		return err
	}

	if *dryRun {
		for _, r := range records {
			fmt.Fprintf(stdout, "[DRY-RUN] %s (%s) targets=%v commands=%d\n",
				r.ExperimentID, r.FaultType, r.TargetHosts, len(r.CommandsExecuted))
			for _, cmd := range r.CommandsExecuted {
				if len(cmd.Argv) > 0 {
					fmt.Fprintf(stdout, "  - [%s@%s] %s\n", cmd.Driver, cmd.Host, strings.Join(cmd.Argv, " "))
				} else {
					fmt.Fprintf(stdout, "  - [%s@%s] %s %s\n", cmd.Driver, cmd.Host, cmd.Method, cmd.URL)
				}
			}
		}
		return nil
	}

	if jsonlRec != nil {
		fmt.Fprintf(stdout, "Run %s finished (%d experiments). Ground truth: %s\n",
			runID, len(records), filepath.Join(*outDir, runID, "ground-truth.jsonl"))
	}
	return nil
}

func cmdRecover(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("recover", flag.ContinueOnError)
	fs.SetOutput(stderr)

	invPath := fs.String("inventory", "inventory.single-host.yaml", "path to inventory YAML")
	stateDir := fs.String("state-dir", "", "override WAL state directory")
	outDir := fs.String("out", "", "optional output directory for recovery ground-truth records")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inv, err := inventory.LoadFile(*invPath)
	if err != nil {
		return err
	}
	if *stateDir != "" {
		inv.StateDir = *stateDir
	}

	env, cleanup, err := buildEnv(inv, "")
	if err != nil {
		return err
	}
	defer cleanup()

	jrn, err := journal.Open(inv.StateDir)
	if err != nil {
		return err
	}
	defer jrn.Close()

	runID := "recover-" + generateRunID()
	var rec recorder.Recorder = recorder.ConsoleRecorder{}
	if strings.TrimSpace(*outDir) != "" {
		jr, err := recorder.NewJSONLRecorder(filepath.Join(*outDir, runID))
		if err != nil {
			return err
		}
		defer jr.Close()
		rec = recorder.NewMultiRecorder(rec, jr)
	}

	eng := engine.New(env, faults.NewDefaultRegistry(), jrn, rec, health.NewGate(), engine.Config{
		RunID:      runID,
		RunnerMeta: runnerMeta(),
	})

	records, err := eng.Reconcile(context.Background())
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Recovered %d pending fault handle(s).\n", len(records))
	return nil
}

func cmdValidate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	invPath := fs.String("inventory", "inventory.single-host.yaml", "path to inventory YAML")
	scenariosDir := fs.String("scenarios-dir", "scenarios", "directory containing SCN-*.yaml")
	scenariosFlag := fs.String("scenarios", "all", "comma-separated scenario IDs or 'all'")
	healthPath := fs.String("health-profiles", "health/profiles.yaml", "path to health gate profiles YAML")
	seed := fs.Int64("seed", 42, "RNG seed for selector resolution")

	if err := fs.Parse(args); err != nil {
		return err
	}

	inv, err := inventory.LoadFile(*invPath)
	if err != nil {
		return err
	}
	if _, err := loadOptionalProfiles(*healthPath); err != nil {
		return err
	}

	reg := faults.NewDefaultRegistry()
	allScenarios, err := scenario.LoadDir(*scenariosDir, reg.KnownTypes())
	if err != nil {
		return err
	}
	items, err := engine.Schedule(allScenarios, splitCSV(*scenariosFlag), 1, *seed, false)
	if err != nil {
		return err
	}

	rng := mathrand.New(mathrand.NewPCG(uint64(*seed), 1))
	for _, it := range items {
		for _, fspec := range it.Instance.Faults {
			plugin, ok := reg.Get(fspec.Type)
			if !ok {
				return fmt.Errorf("%s: unknown fault type %q", it.Key(), fspec.Type)
			}
			targets, err := inv.Resolve(inventory.SelectorFromSpec(fspec.Target), rng)
			if err != nil {
				return fmt.Errorf("%s fault %s: %w", it.Key(), fspec.ID, err)
			}
			if len(targets) == 0 {
				return fmt.Errorf("%s fault %s: selector matched 0 targets", it.Key(), fspec.ID)
			}
			for _, tgt := range targets {
				if err := plugin.Validate(fspec.Params, tgt); err != nil {
					return fmt.Errorf("%s fault %s target %s: %w", it.Key(), fspec.ID, tgt.Name, err)
				}
			}
		}
	}

	fmt.Fprintf(stdout, "OK: inventory %q (%d hosts, %d containers, %d services) + %d scenario instance(s) validated.\n",
		inv.Metadata.Name, len(inv.Hosts), len(inv.Containers), len(inv.Services), len(items))
	return nil
}

func cmdInventory(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || args[0] != "resolve" {
		return errors.New("usage: chaos-runner inventory resolve --inventory <file> --kind container --selector role=worker")
	}
	fs := flag.NewFlagSet("inventory resolve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	invPath := fs.String("inventory", "inventory.single-host.yaml", "path to inventory YAML")
	kind := fs.String("kind", inventory.KindContainer, "node kind: host|container|service")
	selExpr := fs.String("selector", "", "comma-separated key=value label selector")
	pick := fs.String("pick", "all", "pick strategy: all|one|random:N|percent:P")
	seed := fs.Int64("seed", 42, "RNG seed")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	inv, err := inventory.LoadFile(*invPath)
	if err != nil {
		return err
	}
	sel, err := inventory.ParseSimpleSelector(*kind, *selExpr)
	if err != nil {
		return err
	}
	sel.Pick = *pick
	matches, err := inv.Resolve(sel, mathrand.New(mathrand.NewPCG(uint64(*seed), 1)))
	if err != nil {
		return err
	}
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(matches)
}

func cmdFaults(stdout io.Writer) error {
	reg := faults.NewDefaultRegistry()
	for _, name := range reg.Names() {
		fmt.Fprintf(stdout, "%-26s scope=%s\n", name, reg.ScopeOf(name))
	}
	return nil
}

func cmdStress(args []string, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("usage: chaos-runner stress <cpu|thermal> [flags]")
	}
	mode := args[0]
	fs := flag.NewFlagSet("stress "+mode, flag.ContinueOnError)
	fs.SetOutput(stderr)

	threads := fs.Int("threads", 0, "number of worker threads (0 = all CPUs)")
	duty := fs.Float64("duty", 0.9, "CPU duty cycle in (0, 1.0] (cpu mode only)")
	ttlStr := fs.String("ttl", "", "hard self-termination TTL (required, max 30m)")

	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if *ttlStr == "" {
		return errors.New("--ttl is required")
	}
	ttl, err := time.ParseDuration(*ttlStr)
	if err != nil {
		return fmt.Errorf("invalid --ttl %q: %w", *ttlStr, err)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	switch mode {
	case "cpu":
		return stress.RunCPU(ctx, *threads, *duty, ttl)
	case "thermal":
		return stress.RunThermal(ctx, *threads, ttl)
	default:
		return fmt.Errorf("unknown stress mode %q: must be cpu or thermal", mode)
	}
}

func cmdReaper(args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("reaper", flag.ContinueOnError)
	fs.SetOutput(stderr)
	leasePath := fs.String("lease", "", "path to lease JSON file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*leasePath) == "" {
		return errors.New("--lease is required")
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return reaper.RunLease(ctx, *leasePath, clock.Real{}, driver.NewLocalExec(), driver.NewRouterHTTP(10*time.Second))
}

func twoStageSignalContext() (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		defer signal.Stop(sigCh)
		select {
		case <-ctx.Done():
			return
		case sig := <-sigCh:
			log.Printf("received %s — aborting experiment and reverting active faults (press Ctrl-C again to force exit)", sig)
			cancel()
		}
		select {
		case <-sigCh:
			log.Printf("second interrupt received — exiting immediately (WAL & reapers will clean up)")
			os.Exit(130)
		case <-time.After(60 * time.Second):
		}
	}()
	return ctx, cancel
}

func loadOptionalProfiles(path string) (map[string]health.Profile, error) {
	if strings.TrimSpace(path) == "" {
		return map[string]health.Profile{"default": health.DefaultProfile(scenario.ModeFull)}, nil
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return map[string]health.Profile{"default": health.DefaultProfile(scenario.ModeFull)}, nil
	}
	return health.LoadProfiles(path)
}

func splitCSV(raw string) []string {
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func generateRunID() string {
	var b [2]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("run-%s-%s", time.Now().UTC().Format("20060102T150405Z"), hex.EncodeToString(b[:]))
}

func runnerMeta() recorder.RunnerMeta {
	host, _ := os.Hostname()
	return recorder.RunnerMeta{
		Version:        version,
		GitSHA:         gitSHA,
		ControllerHost: host,
		OS:             runtime.GOOS,
	}
}
