package chaoshooks

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTTLRequiredAndBounded(t *testing.T) {
	mgr := NewManager(Config{SandboxDir: t.TempDir(), QuotaDir: t.TempDir()})
	defer mgr.Close()

	srv := httptest.NewServer(mgr.Handler())
	defer srv.Close()

	cases := []struct {
		path string
		body string
	}{
		{"/chaos/latency", `{"delay_ms":100}`},
		{"/chaos/latency", `{"delay_ms":100,"ttl":"45m"}`},
		{"/chaos/memory-leak", `{"rate_mib_s":1}`},
		{"/chaos/disk", `{"phase":"io","write_mib_s":8,"fsync":true}`},
	}
	for _, tc := range cases {
		resp, err := http.Post(srv.URL+tc.path, "application/json", bytes.NewBufferString(tc.body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("POST %s %s: status=%d, want 400", tc.path, tc.body, resp.StatusCode)
		}
	}
}

func TestLatencyLifecycleAndExpiry(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	mgr := NewManager(Config{
		SandboxDir: t.TempDir(),
		NowFn:      func() time.Time { return now },
	})
	defer mgr.Close()

	srv := httptest.NewServer(mgr.Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/chaos/latency", "application/json",
		bytes.NewBufferString(`{"delay_ms":40,"jitter_ms":0,"ttl":"30s"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST latency status=%d, want 202", resp.StatusCode)
	}

	slept := mgr.ApplyLatency(context.Background())
	if slept < 30*time.Millisecond {
		t.Fatalf("ApplyLatency slept %s, want >= 30ms", slept)
	}

	// Advance fake clock past TTL -> auto-reverts.
	now = now.Add(31 * time.Second)
	st := mgr.State()
	if st.Latency.Active {
		t.Fatalf("expected latency to expire after TTL, got %+v", st.Latency)
	}

	// Re-arm and DELETE.
	resp2, err := http.Post(srv.URL+"/chaos/latency", "application/json",
		bytes.NewBufferString(`{"delay_ms":50,"jitter_ms":0,"ttl":"30s"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/chaos/latency", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if mgr.State().Latency.Active {
		t.Fatalf("DELETE /chaos/latency did not deactivate latency")
	}
}

func TestMemoryLeakPersistResumeAndDelete(t *testing.T) {
	sandbox := t.TempDir()
	mgr1 := NewManager(Config{SandboxDir: sandbox})

	srv1 := httptest.NewServer(mgr1.Handler())
	resp, err := http.Post(srv1.URL+"/chaos/memory-leak", "application/json",
		bytes.NewBufferString(`{"rate_mib_s":1,"persist":true,"ttl":"5m"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST memory-leak status=%d, want 202", resp.StatusCode)
	}

	// Persist file must exist in sandbox.
	persistFile := filepath.Join(sandbox, leakStateFileName)
	if _, err := os.Stat(persistFile); err != nil {
		t.Fatalf("expected persist file %s: %v", persistFile, err)
	}
	// Close simulates process shutdown (does NOT delete persist file).
	mgr1.Close()
	srv1.Close()

	// New Manager simulates container restart after OOMKill: leak auto-resumes.
	mgr2 := NewManager(Config{SandboxDir: sandbox})
	defer mgr2.Close()
	if st := mgr2.State(); !st.MemoryLeak.Active || !st.MemoryLeak.Persist {
		t.Fatalf("expected persisted memory leak to auto-resume, got %+v", st.MemoryLeak)
	}

	// DELETE clears both active leak and persist file.
	srv2 := httptest.NewServer(mgr2.Handler())
	defer srv2.Close()
	delReq, _ := http.NewRequest(http.MethodDelete, srv2.URL+"/chaos/memory-leak", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()

	if mgr2.State().MemoryLeak.Active {
		t.Fatalf("expected memory leak inactive after DELETE")
	}
	if _, err := os.Stat(persistFile); !os.IsNotExist(err) {
		t.Fatalf("expected persist file removed after DELETE, got err=%v", err)
	}
}

func TestDiskIOAndCleanup(t *testing.T) {
	sandbox := t.TempDir()
	quota := t.TempDir()
	mgr := NewManager(Config{SandboxDir: sandbox, QuotaDir: quota})
	defer mgr.Close()

	srv := httptest.NewServer(mgr.Handler())
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/chaos/disk", "application/json",
		bytes.NewBufferString(`{"phase":"io","write_mib_s":8,"fsync":true,"ttl":"1m"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /chaos/disk status=%d, want 202", resp.StatusCode)
	}

	deadline := time.Now().Add(2 * time.Second)
	var got DiskStatus
	for time.Now().Before(deadline) {
		getResp, err := http.Get(srv.URL + "/chaos/state")
		if err != nil {
			t.Fatal(err)
		}
		var st StateResponse
		_ = json.NewDecoder(getResp.Body).Decode(&st)
		getResp.Body.Close()
		got = st.Disk
		if got.Writes > 0 {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if got.Writes == 0 || got.BytesWritten == 0 {
		t.Fatalf("expected disk io writes > 0, got %+v", got)
	}

	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/chaos/disk", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()

	if _, err := os.Stat(filepath.Join(sandbox, "chaos-io.dat")); !os.IsNotExist(err) {
		t.Fatalf("expected chaos-io.dat deleted after DELETE, err=%v", err)
	}
}

func TestValidateSubpathRejectsEscape(t *testing.T) {
	root := t.TempDir()
	if _, err := ValidateSubpath(root, "../escape.txt"); err == nil {
		t.Fatal("expected traversal path to be rejected")
	}
	if _, err := ValidateSubpath(root, filepath.Join(root, "abs.txt")); err == nil {
		t.Fatal("expected absolute path to be rejected")
	}
	if _, err := ValidateSubpath(root, "."); err == nil {
		t.Fatal("expected root dot path to be rejected")
	}
	got, err := ValidateSubpath(root, "sub/ok.log")
	if err != nil {
		t.Fatalf("unexpected error for valid relative path: %v", err)
	}
	if filepath.Dir(got) != filepath.Join(root, "sub") {
		t.Fatalf("unexpected resolved path %q", got)
	}
}
