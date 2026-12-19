package faulttest

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault/faults"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

type fakeServicesState struct {
	mu          sync.Mutex
	latencyOn   bool
	leakOn      bool
	diskPhase   string
	diskWrites  int64
	diskENOSPC  int64
	toxics      map[string]map[string]any
	loadProfile map[string]any
	tempC       float64
}

func newFakeWorldBase(t *testing.T) (*World, *fakeServicesState) {
	t.Helper()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	fexec := fake.NewExec("linux")
	fdk := fake.NewDocker()
	fhttp := fake.NewHTTP()

	baseRes := driver.HostResources{Memory: 96 * 1024 * 1024, MemorySwap: 96 * 1024 * 1024}
	fdk.AddContainer("cid-worker", "edge-worker", baseRes)

	svcState := &fakeServicesState{
		toxics:      make(map[string]map[string]any),
		loadProfile: map[string]any{"shape": "constant", "base_rps": 0.5, "concurrency": 1},
		tempC:       52.0,
	}

	fexec.Handler = func(c driver.Command) (driver.Result, error) {
		joined := strings.Join(c.Argv, " ")
		switch {
		case strings.HasPrefix(joined, "docker update"):
			// Replay reaper docker update back onto fdk when called via RunLease.
			id := c.Argv[len(c.Argv)-1]
			var ur driver.UpdateResources
			for i := 0; i < len(c.Argv)-1; i++ {
				if c.Argv[i] == "--cpus" && c.Argv[i+1] == "0" {
					z := 0.0
					ur.CPUs = &z
				}
				if c.Argv[i] == "--cpu-quota" && c.Argv[i+1] == "-1" {
					q := int64(-1)
					ur.CPUQuota = &q
				}
				if c.Argv[i] == "--memory" {
					m := int64(96 * 1024 * 1024)
					ur.MemoryBytes = &m
				}
			}
			_ = fdk.Update(context.Background(), id, ur)
			return driver.Result{}, nil
		case c.Argv[0] == "nproc":
			return driver.Result{Stdout: "8\n"}, nil
		case c.Argv[0] == "kill" && len(c.Argv) >= 3 && c.Argv[1] == "-0":
			fexec.OSName = "linux"
			if fexec.LivePIDs[c.Argv[2]] {
				return driver.Result{}, nil
			}
			return driver.Result{ExitCode: 1}, errors.New("no such process")
		}
		return driver.Result{}, nil
	}

	fhttp.Register("local|127.0.0.1:19091", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svcState.mu.Lock()
		defer svcState.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/chaos/state":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"latency":     map[string]any{"active": svcState.latencyOn, "delay_ms": 1500, "jitter_ms": 200},
				"memory_leak": map[string]any{"active": svcState.leakOn},
				"disk": map[string]any{
					"active":        svcState.diskPhase != "",
					"phase":         svcState.diskPhase,
					"writes":        svcState.diskWrites,
					"enospc_errors": svcState.diskENOSPC,
				},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/chaos/latency":
			svcState.latencyOn = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == "/chaos/latency":
			svcState.latencyOn = false
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/chaos/memory-leak":
			svcState.leakOn = true
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == "/chaos/memory-leak":
			svcState.leakOn = false
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodPost && r.URL.Path == "/chaos/disk":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			phase, _ := body["phase"].(string)
			svcState.diskPhase = phase
			svcState.diskWrites = 12
			if phase == "fill" {
				svcState.diskENOSPC = 3
			}
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete && r.URL.Path == "/chaos/disk":
			svcState.diskPhase = ""
			svcState.diskWrites = 0
			svcState.diskENOSPC = 0
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	fhttp.Register("local|127.0.0.1:18474", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svcState.mu.Lock()
		defer svcState.mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/proxies/edge-worker/toxics":
			var tx map[string]any
			_ = json.NewDecoder(r.Body).Decode(&tx)
			name, _ := tx["name"].(string)
			svcState.toxics[name] = tx
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/proxies/edge-worker/toxics":
			var list []map[string]any
			for _, tx := range svcState.toxics {
				list = append(list, tx)
			}
			_ = json.NewEncoder(w).Encode(list)
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/proxies/edge-worker/toxics/"):
			name := strings.TrimPrefix(r.URL.Path, "/proxies/edge-worker/toxics/")
			if _, ok := svcState.toxics[name]; !ok {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			delete(svcState.toxics, name)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	fhttp.Register("local|127.0.0.1:18090", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svcState.mu.Lock()
		defer svcState.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/control/profile":
			_ = json.NewEncoder(w).Encode(map[string]any{"active": svcState.loadProfile})
		case r.Method == http.MethodPut && r.URL.Path == "/control/profile":
			var p map[string]any
			_ = json.NewDecoder(r.Body).Decode(&p)
			svcState.loadProfile = p
			_ = json.NewEncoder(w).Encode(map[string]any{"active": svcState.loadProfile})
		case r.Method == http.MethodDelete && r.URL.Path == "/control/profile":
			svcState.loadProfile = map[string]any{"shape": "constant", "base_rps": 0.5, "concurrency": 1}
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	fhttp.Register("local|127.0.0.1:9090", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		svcState.mu.Lock()
		val := svcState.tempC
		svcState.mu.Unlock()
		_, _ = io.WriteString(w, `{"status":"success","data":{"result":[{"value":[1797000000,"`+formatFloat(val)+`"]}]}}`)
	}))

	inv := &inventory.Inventory{
		Metadata: inventory.Metadata{Name: "test"},
		Hosts:    []inventory.Host{{Name: "local", Connection: inventory.ConnectionConfig{Driver: inventory.DriverLocal}, Agent: inventory.AgentConfig{Path: "/usr/local/bin/chaos-runner"}}},
		Services: []inventory.Service{{Name: "toxiproxy", Host: "local", Endpoints: map[string]string{"api": "http://127.0.0.1:18474"}}},
	}
	env := &fault.StaticEnv{
		Execs:      map[string]driver.Exec{"local": fexec},
		Dockers:    map[string]driver.Docker{"local": fdk},
		HTTPClient: fhttp,
		Inv:        inv,
		Clk:        clk,
	}

	w := &World{
		Env:    env,
		Exec:   fexec,
		Docker: fdk,
		HTTP:   fhttp,
		Clock:  clk,
		FailOnStep: func(step int) {
			if step == 0 {
				delete(fdk.InjectErrorOn, "update")
				fhttp.ForceErr = nil
				fexec.SpawnErr = nil
				return
			}
			fdk.InjectErrorOn["update"] = errors.New("injected docker update failure")
			fhttp.ForceErr = errors.New("injected http failure")
			fexec.SpawnErr = errors.New("injected spawn failure")
		},
	}
	return w, svcState
}

func formatFloat(f float64) string {
	b, _ := json.Marshal(f)
	return string(b)
}

func TestAllFaultPluginsConformance(t *testing.T) {
	cases := []Case{
		{
			Name:  "container_cpu_throttle",
			Fault: faults.ContainerCPUThrottle{},
			NewWorld: func(t *testing.T) *World {
				w, _ := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Resolve: &inventory.ResolveSpec{ContainerName: "edge-worker"},
				}
				w.Params = map[string]any{"cpus": 0.15}
				w.AssertClean = func(t *testing.T) {
					info, _ := w.Docker.Inspect(context.Background(), "cid-worker")
					if info.HostConfig.NanoCPUs != 0 || info.HostConfig.CPUQuota > 0 {
						t.Fatalf("CPU limit not restored: NanoCPUs=%d CPUQuota=%d", info.HostConfig.NanoCPUs, info.HostConfig.CPUQuota)
					}
				}
				return w
			},
		},
		{
			Name:  "container_memory_limit",
			Fault: faults.ContainerMemoryLimit{},
			NewWorld: func(t *testing.T) *World {
				w, _ := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Resolve: &inventory.ResolveSpec{ContainerName: "edge-worker"},
				}
				w.Params = map[string]any{"memory": "64Mi"}
				w.AssertClean = func(t *testing.T) {
					info, _ := w.Docker.Inspect(context.Background(), "cid-worker")
					if info.HostConfig.Memory != 96*1024*1024 {
						t.Fatalf("Memory limit not restored: got %d, want %d", info.HostConfig.Memory, 96*1024*1024)
					}
				}
				return w
			},
		},
		{
			Name:  "worker_memory_leak",
			Fault: faults.WorkerMemoryLeak{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Resolve:   &inventory.ResolveSpec{ContainerName: "edge-worker"},
					Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
				}
				w.Params = map[string]any{"rate_mib_s": 2.0, "persist": true}
				w.TriggerEffect = func() {
					w.Docker.SimulateOOM("cid-worker", w.Clock.Now(), false) // WSL2 exitCode=137 + RestartCount++
				}
				w.AssertClean = func(t *testing.T) {
					st.mu.Lock()
					defer st.mu.Unlock()
					if st.leakOn {
						t.Fatal("worker memory leak still active")
					}
				}
				return w
			},
		},
		{
			Name:  "worker_latency",
			Fault: faults.WorkerLatency{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
				}
				w.Params = map[string]any{"delay_ms": 1500, "jitter_ms": 200}
				w.AssertClean = func(t *testing.T) {
					st.mu.Lock()
					defer st.mu.Unlock()
					if st.latencyOn {
						t.Fatal("worker latency still active")
					}
				}
				return w
			},
		},
		{
			Name:  "disk_pressure",
			Fault: faults.DiskPressure{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
				}
				w.Params = map[string]any{"phase": "fill", "write_mib_s": 64.0, "fsync": true}
				w.AssertClean = func(t *testing.T) {
					st.mu.Lock()
					defer st.mu.Unlock()
					if st.diskPhase != "" {
						t.Fatalf("disk pressure still active: %s", st.diskPhase)
					}
				}
				return w
			},
		},
		{
			Name:  "network_degradation",
			Fault: faults.NetworkDegradation{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
					Network: &inventory.NetworkRef{Proxy: "toxiproxy", ProxyName: "edge-worker"},
				}
				w.Params = map[string]any{"latency_ms": 200, "jitter_ms": 50, "reset_toxicity": 0.15}
				w.AssertClean = func(t *testing.T) {
					st.mu.Lock()
					defer st.mu.Unlock()
					if len(st.toxics) != 0 {
						t.Fatalf("toxics still remain: %+v", st.toxics)
					}
				}
				return w
			},
		},
		{
			Name:  "host_cpu_stress",
			Fault: faults.HostCPUStress{},
			NewWorld: func(t *testing.T) *World {
				w, _ := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{Kind: inventory.KindHost, Name: "local", Host: "local"}
				w.Params = map[string]any{"threads": "auto-2", "duty": 0.9}
				w.AssertClean = func(t *testing.T) {
					if len(w.Exec.LivePIDs) != 0 {
						t.Fatalf("stress PIDs still alive: %+v", w.Exec.LivePIDs)
					}
				}
				return w
			},
		},
		{
			Name:  "host_thermal_load",
			Fault: faults.HostThermalLoad{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Env.(*fault.StaticEnv).PromURL = "http://127.0.0.1:9090"
				w.Target = inventory.TargetRef{Kind: inventory.KindHost, Name: "local", Host: "local"}
				w.Params = map[string]any{"threads": "all", "min_delta_c": 3.0}
				w.TriggerEffect = func() {
					st.mu.Lock()
					st.tempC = 65.0
					st.mu.Unlock()
				}
				w.AssertClean = func(t *testing.T) {
					if len(w.Exec.LivePIDs) != 0 {
						t.Fatalf("thermal stress PIDs still alive: %+v", w.Exec.LivePIDs)
					}
				}
				return w
			},
		},
		{
			Name:  "load_profile",
			Fault: faults.LoadProfile{},
			NewWorld: func(t *testing.T) *World {
				w, st := newFakeWorldBase(t)
				w.Target = inventory.TargetRef{
					Kind: inventory.KindContainer, Name: "edge-loadgen", Host: "local",
					Endpoints: map[string]string{"control": "http://127.0.0.1:18090"},
				}
				w.Params = map[string]any{"shape": "sine", "base_rps": 4.0, "amplitude_rps": 2.0, "period_sec": 120.0, "concurrency": 4}
				w.AssertClean = func(t *testing.T) {
					st.mu.Lock()
					defer st.mu.Unlock()
					if st.loadProfile["shape"] != "constant" || st.loadProfile["base_rps"] != 0.5 {
						t.Fatalf("load profile not restored to baseline: %+v", st.loadProfile)
					}
				}
				return w
			},
		},
	}

	for _, tc := range cases {
		Run(t, tc)
	}
}

func TestRegistryAndSpecialVerifications(t *testing.T) {
	reg := faults.NewDefaultRegistry()
	if len(reg.Names()) != 9 {
		t.Fatalf("expected 9 registered fault plugins, got %d (%v)", len(reg.Names()), reg.Names())
	}

	// Verify SCN-02 accepts explicit OOM event as well as exitCode=137.
	w, _ := newFakeWorldBase(t)
	logEnv := fault.NewLoggingEnv(w.Env, "inject")
	f := faults.WorkerMemoryLeak{}
	h := &fault.Handle{
		ID: "h-oom", FaultType: f.Type(),
		Target: inventory.TargetRef{
			Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
			Resolve:   &inventory.ResolveSpec{ContainerName: "edge-worker"},
			Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
		},
		Params:   map[string]any{"rate_mib_s": 2.0, "persist": true},
		Deadline: w.Clock.Now().Add(time.Minute),
	}
	if err := f.Capture(context.Background(), logEnv, h); err != nil {
		t.Fatal(err)
	}
	if err := f.Inject(context.Background(), logEnv, h); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Verify(context.Background(), logEnv, h); !errors.Is(err, fault.ErrNotYet) {
		t.Fatalf("expected ErrNotYet before OOM, got %v", err)
	}
	w.Docker.SimulateOOM("cid-worker", w.Clock.Now(), true)
	ev, err := f.Verify(context.Background(), logEnv, h)
	if err != nil {
		t.Fatalf("expected Verify pass after OOM: %v", err)
	}
	if ev.Metrics["oom_events"] != 1 {
		t.Fatalf("expected oom_events=1, got %+v", ev.Metrics)
	}
	if len(logEnv.Audits()) == 0 {
		t.Fatal("LoggingEnv recorded zero audited commands")
	}

	// Verify SCN-03 disk fill emits tmpfs side_effect.
	wDisk, _ := newFakeWorldBase(t)
	df := faults.DiskPressure{}
	hd := &fault.Handle{
		ID: "h-disk", FaultType: df.Type(),
		Target: inventory.TargetRef{
			Kind: inventory.KindContainer, Name: "edge-worker", Host: "local",
			Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
		},
		Params:   map[string]any{"phase": "fill"},
		Deadline: wDisk.Clock.Now().Add(time.Minute),
	}
	_ = df.Capture(context.Background(), wDisk.Env, hd)
	_ = df.Inject(context.Background(), wDisk.Env, hd)
	diskEv, err := df.Verify(context.Background(), wDisk.Env, hd)
	if err != nil {
		t.Fatalf("disk fill verify failed: %v", err)
	}
	if len(diskEv.SideEffects) != 1 || diskEv.SideEffects[0].ApproxMiB != 8 {
		t.Fatalf("expected 8 MiB side effect for disk fill, got %+v", diskEv.SideEffects)
	}
}

func TestFaultRegistryScopes(t *testing.T) {
	reg := faults.NewDefaultRegistry()
	expected := map[string]string{
		"container_cpu_throttle": fault.ScopeInfra,
		"container_memory_limit": fault.ScopeInfra,
		"host_cpu_stress":        fault.ScopeInfra,
		"host_thermal_load":      fault.ScopeInfra,
		"network_degradation":    fault.ScopeInfra,
		"worker_memory_leak":     fault.ScopeAppHook,
		"worker_latency":         fault.ScopeAppHook,
		"disk_pressure":          fault.ScopeAppHook,
		"load_profile":           fault.ScopeAppHook,
	}
	for name, want := range expected {
		if got := reg.ScopeOf(name); got != want {
			t.Fatalf("ScopeOf(%q) = %q, want %q", name, got, want)
		}
	}
}
