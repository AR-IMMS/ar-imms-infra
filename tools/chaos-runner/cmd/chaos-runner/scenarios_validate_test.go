package main

import (
	"bytes"
	"path/filepath"
	"testing"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/engine"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault/faults"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
)

func TestShippedInventoriesAndScenariosValidate(t *testing.T) {
	root := filepath.Join("..", "..")
	scnDir := filepath.Join(root, "scenarios")
	healthPath := filepath.Join(root, "health", "profiles.yaml")

	reg := faults.NewDefaultRegistry()
	scs, err := scenario.LoadDir(scnDir, reg.KnownTypes())
	if err != nil {
		t.Fatalf("LoadDir(%s): %v", scnDir, err)
	}
	if len(scs) != 7 {
		t.Fatalf("expected 7 scenarios (SCN-00..SCN-06), got %d", len(scs))
	}
	items, err := engine.Schedule(scs, []string{"all"}, 1, 42, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 8 {
		t.Fatalf("expected 8 expanded scenario instances (SCN-01 has 2 variants), got %d", len(items))
	}

	for _, invName := range []string{"inventory.single-host.yaml", "inventory.cluster.example.yaml"} {
		invPath := filepath.Join(root, invName)
		var out, errBuf bytes.Buffer
		if err := execute([]string{
			"validate",
			"--inventory", invPath,
			"--scenarios-dir", scnDir,
			"--health-profiles", healthPath,
		}, &out, &errBuf); err != nil {
			t.Fatalf("validate %s failed: %v (stderr=%s)", invName, err, errBuf.String())
		}

		out.Reset()
		if err := execute([]string{
			"plan",
			"--inventory", invPath,
			"--scenarios-dir", scnDir,
			"--health-profiles", healthPath,
		}, &out, &errBuf); err != nil {
			t.Fatalf("plan %s failed: %v (stderr=%s)", invName, err, errBuf.String())
		}
	}
}
