package loadgen

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestProfileValidation(t *testing.T) {
	valid := []Profile{
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 1, FailRate: 0.05},
		{Shape: ShapeSine, BaseRPS: 4, AmplitudeRPS: 2, PeriodSec: 60, Concurrency: 4, PingRatio: 0.2, TTL: "5m"},
		{Shape: ShapeSpike, BaseRPS: 5, AmplitudeRPS: 35, PeriodSec: 30, Concurrency: 32, TTL: "90s"},
	}
	for i, p := range valid {
		if err := p.Validate(); err != nil {
			t.Fatalf("case %d unexpected error: %v", i, err)
		}
	}

	invalid := []Profile{
		{Shape: "triangle", BaseRPS: 2, Concurrency: 1},
		{Shape: ShapeConstant, BaseRPS: 0, Concurrency: 1},
		{Shape: ShapeConstant, BaseRPS: 501, Concurrency: 1},
		{Shape: ShapeSine, BaseRPS: 4, AmplitudeRPS: 2, PeriodSec: 0, Concurrency: 1},
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 0},
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 1, FailRate: 1.5},
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 1, PingRatio: -0.1},
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 1, TTL: "45m"},
		{Shape: ShapeConstant, BaseRPS: 2, Concurrency: 1, TTL: "-5s"},
	}
	for i, p := range invalid {
		if err := p.Validate(); err == nil {
			t.Fatalf("case %d expected validation error for %+v", i, p)
		}
	}
}

func TestTargetRPSShapes(t *testing.T) {
	sine := Profile{Shape: ShapeSine, BaseRPS: 4, AmplitudeRPS: 2, PeriodSec: 100, Concurrency: 1}
	if got := sine.TargetRPS(0); math.Abs(got-4.0) > 1e-6 {
		t.Fatalf("sine t=0: got %v, want 4", got)
	}
	if got := sine.TargetRPS(25 * time.Second); math.Abs(got-6.0) > 1e-6 {
		t.Fatalf("sine t=T/4: got %v, want 6", got)
	}
	if got := sine.TargetRPS(75 * time.Second); math.Abs(got-2.0) > 1e-6 {
		t.Fatalf("sine t=3T/4: got %v, want 2", got)
	}

	spike := Profile{Shape: ShapeSpike, BaseRPS: 5, AmplitudeRPS: 25, PeriodSec: 10, Concurrency: 1}
	if got := spike.TargetRPS(1 * time.Second); got != 30 {
		t.Fatalf("spike active phase: got %v, want 30", got)
	}
	if got := spike.TargetRPS(5 * time.Second); got != 5 {
		t.Fatalf("spike quiet phase: got %v, want 5", got)
	}
}

func TestControlHTTPEndpointsAndTTLExpiry(t *testing.T) {
	boot := BootProfileFromEnv(2*time.Second, 0.05)
	ctrl := NewController("http://example/api/order", "http://example/api/ping", boot, nil)

	fakeNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	ctrl.nowFn = func() time.Time { return fakeNow }

	srv := httptest.NewServer(ctrl.Handler())
	defer srv.Close()

	// PUT valid profile with 60s TTL.
	body := `{"shape":"constant","base_rps":25,"concurrency":8,"fail_rate":0,"ping_ratio":0.3,"ttl":"60s"}`
	req, _ := http.NewRequest(http.MethodPut, srv.URL+"/control/profile", bytes.NewBufferString(body))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT status=%d, want 200", resp.StatusCode)
	}

	// Verify active state before expiry.
	getResp, err := http.Get(srv.URL + "/control/profile")
	if err != nil {
		t.Fatal(err)
	}
	var st StateResponse
	if err := json.NewDecoder(getResp.Body).Decode(&st); err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if st.Active.BaseRPS != 25 || st.ExpiresAt == nil {
		t.Fatalf("unexpected state before TTL expiry: %+v", st)
	}

	// Advance fake clock past TTL and confirm automatic revert to boot profile.
	fakeNow = fakeNow.Add(61 * time.Second)
	getResp2, err := http.Get(srv.URL + "/control/profile")
	if err != nil {
		t.Fatal(err)
	}
	var st2 StateResponse
	if err := json.NewDecoder(getResp2.Body).Decode(&st2); err != nil {
		t.Fatal(err)
	}
	getResp2.Body.Close()
	if st2.Active.BaseRPS != boot.BaseRPS || st2.ExpiresAt != nil {
		t.Fatalf("expected revert to boot profile after TTL, got %+v", st2)
	}

	// Invalid profile should return 400.
	badReq, _ := http.NewRequest(http.MethodPut, srv.URL+"/control/profile", bytes.NewBufferString(`{"shape":"bad","base_rps":1,"concurrency":1}`))
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad PUT status=%d, want 400", badResp.StatusCode)
	}

	// DELETE resets immediately.
	_, _ = ctrl.SetProfile(Profile{Shape: ShapeConstant, BaseRPS: 10, Concurrency: 2})
	delReq, _ := http.NewRequest(http.MethodDelete, srv.URL+"/control/profile", nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	delResp.Body.Close()
	if st3 := ctrl.State(); st3.Active.BaseRPS != boot.BaseRPS {
		t.Fatalf("DELETE did not reset to boot: %+v", st3)
	}
}

func TestControllerDispatchesOrderAndPing(t *testing.T) {
	var orders, fails, pings atomic.Int64
	gw := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/ping":
			pings.Add(1)
		case "/api/order":
			orders.Add(1)
			if r.URL.Query().Get("fail") == "true" {
				fails.Add(1)
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer gw.Close()

	prof := Profile{
		Shape:       ShapeConstant,
		BaseRPS:     40,
		Concurrency: 4,
		FailRate:    0.5,
		PingRatio:   0.5,
		Seed:        42,
	}
	ctrl := NewController(gw.URL+"/api/order", gw.URL+"/api/ping", prof, gw.Client())

	ctx, cancel := context.WithTimeout(context.Background(), 350*time.Millisecond)
	defer cancel()
	ctrl.Run(ctx)

	if orders.Load() == 0 || pings.Load() == 0 {
		t.Fatalf("expected both order and ping requests, got orders=%d pings=%d", orders.Load(), pings.Load())
	}
	if fails.Load() == 0 {
		t.Fatalf("expected some fail=true order requests, got 0 out of %d orders", orders.Load())
	}
}
