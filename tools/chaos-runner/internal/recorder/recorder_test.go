package recorder

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONLRecorderWritesManifestEventsAndRedactedGroundTruth(t *testing.T) {
	dir := t.TempDir()
	rec, err := NewJSONLRecorder(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rec.Close()

	if err := rec.WriteManifest(RunManifest{
		SchemaVersion: SchemaVersion,
		RunID:         "run-1",
		StartedAt:     time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC),
		Mode:          "fast-demo",
		Seed:          42,
		Inventory:     "single-host",
		PlannedOrder:  []string{"SCN-00/default"},
	}); err != nil {
		t.Fatal(err)
	}

	t0 := time.Date(2026, 12, 11, 10, 1, 0, 0, time.UTC)
	t1 := t0.Add(2 * time.Second)
	r := &Record{
		RunID:        "run-1",
		ExperimentID: "run-1/SCN-02/default/r0",
		ScenarioID:   "SCN-02",
		Variant:      "default",
		Mode:         "fast-demo",
		Seed:         42,
		Inventory:    "single-host",
		FaultType:    "worker_memory_leak",
		TargetHosts:  []string{"local"},
		Faults: []FaultRecord{{
			FaultID:     "leak",
			FaultType:   "worker_memory_leak",
			TargetHosts: []string{"local"},
			RequestedAt: &t0,
			InjectedAt:  &t1,
			Status:      StatusCompleted,
		}},
		CommandsExecuted: []CommandAudit{
			{At: t0, Phase: "inject", Driver: "http", Host: "local", URL: "http://127.0.0.1:19091/chaos/memory-leak?token=secret123", Status: 202},
			{At: t0, Phase: "inject", Driver: "ssh", Host: "vm", Argv: []string{"ssh", "-i", "/home/u/.ssh/id_ed25519", "host", "cmd"}},
		},
		Status: StatusCompleted,
	}

	_ = rec.ExperimentStarted(context.Background(), r)
	_ = rec.FaultInjected(context.Background(), r, &r.Faults[0])
	_ = rec.FaultReverted(context.Background(), r, &r.Faults[0])
	if err := rec.ExperimentFinished(context.Background(), r); err != nil {
		t.Fatal(err)
	}

	gtRaw, err := os.ReadFile(filepath.Join(dir, "ground-truth.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(gtRaw), "secret123") || strings.Contains(string(gtRaw), "id_ed25519") {
		t.Fatalf("ground-truth.jsonl leaked sensitive secrets: %s", string(gtRaw))
	}
	var decoded Record
	if err := json.Unmarshal(gtRaw, &decoded); err != nil {
		t.Fatalf("invalid ground-truth.jsonl: %v", err)
	}
	if decoded.SchemaVersion != SchemaVersion || decoded.Status != StatusCompleted {
		t.Fatalf("unexpected decoded record: %+v", decoded)
	}

	evRaw, err := os.ReadFile(filepath.Join(dir, "events.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Split(strings.TrimSpace(string(evRaw)), "\n"); len(lines) != 4 {
		t.Fatalf("expected 4 lifecycle events, got %d", len(lines))
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGrafanaRecorderCreatesAndClosesRegionAndIgnores500(t *testing.T) {
	var methods []string
	var paths []string
	var authHeader string
	statusToReturn := http.StatusOK

	client := &http.Client{
		Transport: roundTripperFunc(func(r *http.Request) (*http.Response, error) {
			methods = append(methods, r.Method)
			paths = append(paths, r.URL.Path)
			authHeader = r.Header.Get("Authorization")
			rec := httptest.NewRecorder()
			rec.WriteHeader(statusToReturn)
			if statusToReturn == http.StatusOK && r.Method == http.MethodPost {
				_, _ = io.WriteString(rec, `{"id":77}`)
			}
			return rec.Result(), nil
		}),
	}

	g := NewGrafanaRecorder("http://grafana.local:3000", "tok-abc", client)
	t0 := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	r := &Record{ExperimentID: "exp-1", ScenarioID: "SCN-04", Variant: "default"}
	f := &FaultRecord{FaultID: "net", FaultType: "network_degradation", TargetHosts: []string{"local"}, InjectedAt: &t0, RevertedAt: &t1}

	if err := g.FaultInjected(context.Background(), r, f); err != nil {
		t.Fatal(err)
	}
	if err := g.FaultReverted(context.Background(), r, f); err != nil {
		t.Fatal(err)
	}
	if len(methods) != 2 || methods[0] != http.MethodPost || methods[1] != http.MethodPatch {
		t.Fatalf("unexpected grafana calls: methods=%v paths=%v", methods, paths)
	}
	if paths[1] != "/api/annotations/77" || authHeader != "Bearer tok-abc" {
		t.Fatalf("unexpected patch path=%q auth=%q", paths[1], authHeader)
	}

	// Verify 500 error is non-fatal.
	statusToReturn = http.StatusInternalServerError
	if err := g.FaultInjected(context.Background(), r, f); err != nil {
		t.Fatalf("Grafana 500 must be non-fatal, got %v", err)
	}

	// Verify user:pass uses Basic Auth.
	statusToReturn = http.StatusOK
	gBasic := NewGrafanaRecorder("http://grafana.local:3000", "admin:secret", client)
	if err := gBasic.FaultInjected(context.Background(), r, f); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(authHeader, "Basic ") {
		t.Fatalf("expected Basic auth header for user:pass token, got %q", authHeader)
	}
}
