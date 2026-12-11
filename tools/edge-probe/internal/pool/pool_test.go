package pool

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedPoolExhaustionAndRelease(t *testing.T) {
	p := New(2)
	ctx := context.Background()

	if _, inUse, err := p.Acquire(ctx, 50*time.Millisecond); err != nil || inUse != 1 {
		t.Fatalf("acquire 1: inUse=%d err=%v", inUse, err)
	}
	if _, inUse, err := p.Acquire(ctx, 50*time.Millisecond); err != nil || inUse != 2 {
		t.Fatalf("acquire 2: inUse=%d err=%v", inUse, err)
	}

	if _, _, err := p.Acquire(ctx, 25*time.Millisecond); !errors.Is(err, ErrExhausted) {
		t.Fatalf("acquire 3: got %v, want ErrExhausted", err)
	}

	p.Release()
	if _, inUse, err := p.Acquire(ctx, 50*time.Millisecond); err != nil || inUse != 2 {
		t.Fatalf("acquire after release: inUse=%d err=%v", inUse, err)
	}
	p.Release()
	p.Release()
	if p.InUse() != 0 {
		t.Fatalf("final inUse=%d, want 0", p.InUse())
	}
}

func TestUnboundedPoolNeverBlocks(t *testing.T) {
	p := New(0)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, err := p.Acquire(context.Background(), 5*time.Millisecond); err != nil {
				t.Errorf("unexpected acquire error: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
			p.Release()
		}()
	}
	wg.Wait()
	if p.InUse() != 0 {
		t.Fatalf("final inUse=%d, want 0", p.InUse())
	}
}

func TestDoWithRetryOnConnErrorOnly(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n <= 2 {
			// Force an abrupt TCP close without writing an HTTP response (simulates reset_peer).
			if hj, ok := w.(http.Hijacker); ok {
				conn, _, err := hj.Hijack()
				if err == nil {
					_ = conn.Close()
					return
				}
			}
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()

	var retried []int
	resp, retries, err := DoWithRetry(context.Background(), srv.Client(), func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	}, 2, func(attempt int, _ error) {
		retried = append(retried, attempt)
	})
	if err != nil {
		t.Fatalf("DoWithRetry failed: %v", err)
	}
	resp.Body.Close()
	if retries != 2 || len(retried) != 2 {
		t.Fatalf("retries=%d retried=%v, want 2", retries, retried)
	}

	// HTTP 500 must NOT trigger retries.
	var err500Attempts atomic.Int32
	srv500 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		err500Attempts.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv500.Close()

	resp500, retries500, err := DoWithRetry(context.Background(), srv500.Client(), func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, srv500.URL, nil)
	}, 2, nil)
	if err != nil {
		t.Fatalf("unexpected transport error on 500: %v", err)
	}
	resp500.Body.Close()
	if retries500 != 0 || err500Attempts.Load() != 1 {
		t.Fatalf("HTTP 500 should not retry: retries=%d attempts=%d", retries500, err500Attempts.Load())
	}
}

func TestDoWithRetryDoesNotRetryTimeout(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		time.Sleep(150 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := &http.Client{Timeout: 30 * time.Millisecond}
	_, retries, err := DoWithRetry(context.Background(), client, func(ctx context.Context) (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	}, 2, nil)
	if !IsTimeout(err) {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if retries != 0 || attempts.Load() != 1 {
		t.Fatalf("timeout must not retry: retries=%d attempts=%d", retries, attempts.Load())
	}
}
