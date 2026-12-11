package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

func writeTempFixtures(t *testing.T) (invPath, scnDir string) {
	t.Helper()
	dir := t.TempDir()
	invPath = filepath.Join(dir, "inv.yaml")
	invYAML := `apiVersion: chaos.ar-imms/v1
kind: Inventory
metadata: { name: cli-test }
hosts:
  - name: local
    connection: { driver: local }
    labels: { role: host, os: auto, tags: [physical, thermal-capable] }
containers:
  - name: edge-worker
    host: local
    resolve: { compose_project: ar-imms-edge-probe, compose_service: edge-worker }
    labels: { role: worker, app: edge-probe }
    endpoints: { chaos: http://127.0.0.1:19091 }
`
	if err := os.WriteFile(invPath, []byte(invYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	scnDir = filepath.Join(dir, "scenarios")
	if err := os.MkdirAll(scnDir, 0o755); err != nil {
		t.Fatal(err)
	}
	scnYAML := `apiVersion: chaos.ar-imms/v1
kind: Scenario
metadata: { id: SCN-06, name: Pool Exhaustion }
timeline:
  full:      { baseline: 10m, fault: 6m, recovery: 5m }
  fast-demo: { baseline: 60s, fault: 90s, recovery: 60s }
faults:
  - id: slow-worker
    type: worker_latency
    target: { kind: container, match_labels: { role: worker } }
    params: { delay_ms: 1500, jitter_ms: 200 }
`
	if err := os.WriteFile(filepath.Join(scnDir, "SCN-06.yaml"), []byte(scnYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	return invPath, scnDir
}

func TestCLIValidatePlanAndInventoryResolve(t *testing.T) {
	invPath, scnDir := writeTempFixtures(t)

	var out, errBuf bytes.Buffer
	if err := execute([]string{"validate", "--inventory", invPath, "--scenarios-dir", scnDir, "--health-profiles", ""}, &out, &errBuf); err != nil {
		t.Fatalf("validate failed: %v (stderr=%s)", err, errBuf.String())
	}
	if !strings.Contains(out.String(), "OK:") {
		t.Fatalf("unexpected validate output: %s", out.String())
	}

	out.Reset()
	if err := execute([]string{"plan", "--inventory", invPath, "--scenarios-dir", scnDir, "--health-profiles", ""}, &out, &errBuf); err != nil {
		t.Fatalf("plan failed: %v", err)
	}
	if !strings.Contains(out.String(), "[DRY-RUN]") || !strings.Contains(out.String(), "worker_latency") {
		t.Fatalf("unexpected plan output: %s", out.String())
	}

	out.Reset()
	if err := execute([]string{"inventory", "resolve", "--inventory", invPath, "--kind", "container", "--selector", "role=worker"}, &out, &errBuf); err != nil {
		t.Fatalf("inventory resolve failed: %v", err)
	}
	var resolved []inventory.TargetRef
	if err := json.Unmarshal(out.Bytes(), &resolved); err != nil {
		t.Fatalf("invalid json from inventory resolve: %v", err)
	}
	if len(resolved) != 1 || resolved[0].Name != "edge-worker" {
		t.Fatalf("unexpected resolved targets: %+v", resolved)
	}
}
