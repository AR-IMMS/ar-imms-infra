package reaper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
)

func TestReaperFiresAtDeadline(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	fexec := fake.NewExec("linux")
	fhttp := fake.NewHTTP()

	httpReverted := false
	fhttp.Register("local", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			httpReverted = true
		}
		w.WriteHeader(http.StatusOK)
	}))

	lp := filepath.Join(dir, "h1.json")
	lease := Lease{
		HandleID: "h1",
		Host:     "local",
		Deadline: start.Add(10 * time.Second),
		Actions: []fault.ReaperAction{
			{Argv: []string{"docker", "update", "--cpus", "0", "cid-1"}},
			{HTTP: &fault.HTTPAction{Method: http.MethodDelete, URL: "http://127.0.0.1:18474/proxies/edge-worker/toxics/lat"}},
		},
	}
	raw, _ := json.Marshal(lease)
	if err := os.WriteFile(lp, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- RunLease(context.Background(), lp, clk, fexec, fhttp)
	}()

	// Wait until RunLease has read/closed lp and started its ticker.
	for clk.TickerCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	// Advance 9s -> must NOT fire yet.
	for i := 0; i < 9; i++ {
		clk.Advance(time.Second)
		time.Sleep(time.Millisecond)
	}
	if len(fexec.Runs) != 0 || httpReverted {
		t.Fatalf("reaper fired prematurely before deadline")
	}

	// Advance past deadline -> fires both actions and deletes lease.
	clk.Advance(2 * time.Second)
	if err := <-done; err != nil {
		t.Fatalf("RunLease error: %v", err)
	}
	if len(fexec.Runs) != 1 || !httpReverted {
		t.Fatalf("expected cli+http actions to execute, runs=%d httpReverted=%v", len(fexec.Runs), httpReverted)
	}
	if _, err := os.Stat(lp); !os.IsNotExist(err) {
		t.Fatalf("expected lease file removed after firing")
	}
}

func TestReaperExitsCleanlyWhenDisarmed(t *testing.T) {
	dir := t.TempDir()
	start := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	clk := clock.NewFake(start)
	fexec := fake.NewExec("linux")
	fhttp := fake.NewHTTP()
	_ = httptest.NewRecorder()

	lp := filepath.Join(dir, "h2.json")
	lease := Lease{
		HandleID: "h2",
		Host:     "local",
		Deadline: start.Add(10 * time.Second),
		Actions:  []fault.ReaperAction{{Argv: []string{"docker", "update", "--cpus", "0", "cid-1"}}},
	}
	raw, _ := json.Marshal(lease)
	if err := os.WriteFile(lp, raw, 0o644); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		done <- RunLease(context.Background(), lp, clk, fexec, fhttp)
	}()

	for clk.TickerCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	if err := os.Remove(lp); err != nil {
		t.Fatal(err)
	}
	clk.Advance(time.Second)
	if err := <-done; err != nil {
		t.Fatalf("RunLease error after disarm: %v", err)
	}
	if len(fexec.Runs) != 0 {
		t.Fatalf("disarmed reaper must not execute revert actions")
	}
}
