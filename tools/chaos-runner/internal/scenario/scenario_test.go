package scenario

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndExpandVariants(t *testing.T) {
	dir := t.TempDir()
	content := `apiVersion: chaos.ar-imms/v1
kind: Scenario
metadata:
  id: SCN-01
  name: CPU Saturation
timeline:
  full:      { baseline: 10m, fault: 6m, recovery: 5m }
  fast-demo: { baseline: 60s, fault: 90s, recovery: 60s }
variants:
  - id: container-throttle
    faults:
      - id: throttle
        type: container_cpu_throttle
        target: { kind: container, match_labels: { role: worker } }
        params: { cpus: 0.15 }
  - id: host-contention
    faults:
      - id: host-cpu
        type: host_cpu_stress
        target: { kind: host, match_labels: { role: host } }
        params: { threads: auto-2, duty: 0.9 }
`
	if err := os.WriteFile(filepath.Join(dir, "SCN-01.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	known := map[string]struct{}{
		"container_cpu_throttle": {},
		"host_cpu_stress":        {},
	}
	scenarios, err := LoadDir(dir, known)
	if err != nil {
		t.Fatalf("LoadDir failed: %v", err)
	}
	if len(scenarios) != 1 {
		t.Fatalf("got %d scenarios, want 1", len(scenarios))
	}
	instances := scenarios[0].Expand()
	if len(instances) != 2 {
		t.Fatalf("got %d instances, want 2", len(instances))
	}
	if instances[0].VariantID != "container-throttle" || instances[1].VariantID != "host-contention" {
		t.Fatalf("unexpected variants: %+v", instances)
	}
}

func TestValidateRejectsUnknownFaultType(t *testing.T) {
	dir := t.TempDir()
	content := `apiVersion: chaos.ar-imms/v1
kind: Scenario
metadata: { id: SCN-BAD, name: Bad }
timeline:
  full:      { baseline: 10m, fault: 6m, recovery: 5m }
  fast-demo: { baseline: 60s, fault: 90s, recovery: 60s }
faults:
  - id: oops
    type: nonexistent_fault
    target: { kind: container, match_labels: { role: worker } }
`
	if err := os.WriteFile(filepath.Join(dir, "bad.yaml"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	known := map[string]struct{}{"worker_latency": {}}
	if _, err := LoadDir(dir, known); err == nil {
		t.Fatal("expected LoadDir to reject unknown fault type")
	}
}
