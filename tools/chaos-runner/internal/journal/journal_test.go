package journal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

func TestJournalBeginEndPendingAndCompact(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer j.Close()

	h1 := fault.Handle{
		ID:        "h1",
		FaultType: "container_cpu_throttle",
		Target:    inventory.TargetRef{Kind: "container", Name: "edge-worker", Host: "local"},
		State:     json.RawMessage(`{"orig_cpus":0}`),
		Phase:     fault.PhaseCaptured,
		CreatedAt: time.Now().UTC(),
	}
	h2 := fault.Handle{
		ID:        "h2",
		FaultType: "network_degradation",
		Target:    inventory.TargetRef{Kind: "container", Name: "edge-worker", Host: "local"},
		Phase:     fault.PhaseCaptured,
		CreatedAt: time.Now().UTC(),
	}

	if err := j.Begin(h1); err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(h2); err != nil {
		t.Fatal(err)
	}
	h1.Phase = fault.PhaseInjected
	if err := j.Update(h1); err != nil {
		t.Fatal(err)
	}
	if err := j.End("h1", OutcomeReverted); err != nil {
		t.Fatal(err)
	}

	pending, err := j.Pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending) != 1 || pending[0].ID != "h2" {
		t.Fatalf("expected only h2 pending, got %+v", pending)
	}

	if err := j.Compact(); err != nil {
		t.Fatal(err)
	}
	pending2, err := j.Pending()
	if err != nil {
		t.Fatal(err)
	}
	if len(pending2) != 1 || pending2[0].ID != "h2" {
		t.Fatalf("after Compact expected only h2 pending, got %+v", pending2)
	}
}

func TestJournalToleratesTornLastLine(t *testing.T) {
	dir := t.TempDir()
	j, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Begin(fault.Handle{ID: "h-ok", FaultType: "worker_latency"}); err != nil {
		t.Fatal(err)
	}
	_ = j.Close()

	// Append a partial truncated JSON line to simulate power loss mid-write.
	walPath := filepath.Join(dir, "wal.jsonl")
	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString(`{"op":"begin","id":"torn"`)
	_ = f.Close()

	j2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j2.Close()

	pending, err := j2.Pending()
	if err != nil {
		t.Fatalf("Pending failed on torn last line: %v", err)
	}
	if len(pending) != 1 || pending[0].ID != "h-ok" {
		t.Fatalf("expected [h-ok], got %+v", pending)
	}
}

func TestJournalLockPreventsConcurrentRunner(t *testing.T) {
	dir := t.TempDir()
	j1, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer j1.Close()

	if _, err := Open(dir); err == nil {
		t.Fatal("expected second Open on same state_dir to fail due to runner.lock")
	}
}
