package health

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

func TestHealthGateConsecutivePassesAndToxicsFailure(t *testing.T) {
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	fdk := fake.NewDocker()
	fdk.AddContainer("cid-w", "edge-worker", driver.HostResources{})
	fdk.AddContainer("cid-g", "edge-gateway", driver.HostResources{})

	fhttp := fake.NewHTTP()
	toxicsBody := `{"edge-worker":{"toxics":[]}}`
	fhttp.Register("local|127.0.0.1:18474", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(toxicsBody))
	}))
	fhttp.Register("local|127.0.0.1:18080", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	fhttp.Register("local|127.0.0.1:19091", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"latency":{"active":false},"memory_leak":{"active":false},"disk":{"active":false}}`))
	}))

	inv := &inventory.Inventory{
		Metadata: inventory.Metadata{Name: "test"},
		StateDir: t.TempDir(),
		Hosts:    []inventory.Host{{Name: "local", Connection: inventory.ConnectionConfig{Driver: inventory.DriverLocal}}},
		Containers: []inventory.Container{
			{
				Name: "edge-worker", Host: "local",
				Resolve:   inventory.ResolveSpec{ContainerName: "edge-worker"},
				Labels:    inventory.Labels{Values: map[string]string{"role": "worker"}},
				Endpoints: map[string]string{"chaos": "http://127.0.0.1:19091"},
			},
			{
				Name: "edge-gateway", Host: "local",
				Resolve:   inventory.ResolveSpec{ContainerName: "edge-gateway"},
				Labels:    inventory.Labels{Values: map[string]string{"role": "gateway"}},
				Endpoints: map[string]string{"health": "http://127.0.0.1:18080/healthz", "ping": "http://127.0.0.1:18080/api/ping"},
			},
		},
		Services: []inventory.Service{
			{
				Name: "toxiproxy", Host: "local",
				Labels:    inventory.Labels{Values: map[string]string{"role": "netproxy"}},
				Endpoints: map[string]string{"api": "http://127.0.0.1:18474"},
			},
		},
	}

	env := &fault.StaticEnv{
		Dockers:    map[string]driver.Docker{"local": fdk},
		HTTPClient: fhttp,
		Inv:        inv,
		Clk:        clk,
	}

	gate := NewGate()
	cfg := Config{
		StateDir: inv.StateDir,
		Profile: Profile{
			Timeout:     scenario.Duration{Duration: 20 * time.Second},
			Interval:    scenario.Duration{Duration: 5 * time.Second},
			Consecutive: 3,
			PingSamples: 5,
		},
	}

	done := make(chan Result, 1)
	go func() { done <- gate.Check(context.Background(), env, cfg) }()

	for clk.TickerCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	clk.Advance(5 * time.Second)
	clk.Advance(5 * time.Second)

	res := <-done
	if !res.Passed {
		t.Fatalf("expected healthy gate to pass, got reason=%q", res.Reason)
	}

	// Lingering toxic must fail the gate.
	toxicsBody = `{"edge-worker":{"toxics":[{"name":"lat"}]}}`
	done2 := make(chan Result, 1)
	go func() { done2 <- gate.Check(context.Background(), env, cfg) }()
	for clk.TickerCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	for i := 0; i < 5; i++ {
		clk.Advance(5 * time.Second)
		time.Sleep(time.Millisecond)
	}
	res2 := <-done2
	if res2.Passed {
		t.Fatalf("expected gate to fail when toxics remain")
	}
}
