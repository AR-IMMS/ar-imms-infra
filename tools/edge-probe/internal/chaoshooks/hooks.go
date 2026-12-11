package chaoshooks

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

// MaxTTL caps every fault hook duration to ensure automatic dead-man reversion.
const MaxTTL = 30 * time.Minute

// Config configures the edge-worker chaos hooks manager.
type Config struct {
	SandboxDir string
	QuotaDir   string
	NowFn      func() time.Time
}

// LatencyRequest is the JSON body for POST /chaos/latency.
type LatencyRequest struct {
	DelayMS  int64  `json:"delay_ms"`
	JitterMS int64  `json:"jitter_ms"`
	TTL      string `json:"ttl"`
}

// MemoryLeakRequest is the JSON body for POST /chaos/memory-leak.
type MemoryLeakRequest struct {
	RateMiBS float64 `json:"rate_mib_s"`
	Persist  bool    `json:"persist"`
	TTL      string  `json:"ttl"`
}

// DiskRequest is the JSON body for POST /chaos/disk.
type DiskRequest struct {
	Phase     string  `json:"phase"`
	WriteMiBS float64 `json:"write_mib_s"`
	Fsync     bool    `json:"fsync"`
	TTL       string  `json:"ttl"`
}

// LatencyStatus summarizes the active latency injection configuration.
type LatencyStatus struct {
	Active    bool       `json:"active"`
	DelayMS   int64      `json:"delay_ms,omitempty"`
	JitterMS  int64      `json:"jitter_ms,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// StateResponse is returned by GET /chaos/state and mutation endpoints.
type StateResponse struct {
	Latency    LatencyStatus `json:"latency"`
	MemoryLeak MemoryStatus  `json:"memory_leak"`
	Disk       DiskStatus    `json:"disk"`
}

// Manager coordinates latency, memory-leak, and disk-pressure fault hooks.
type Manager struct {
	nowFn  func() time.Time
	memory *MemoryController
	disk   *DiskController

	latMu      sync.Mutex
	latActive  bool
	latDelay   time.Duration
	latJitter  time.Duration
	latExpires time.Time
	latGen     uint64
	latTimer   *time.Timer
}

// NewManager initializes a Manager and resumes any unexpired persistent memory leak.
func NewManager(cfg Config) *Manager {
	nowFn := cfg.NowFn
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Manager{
		nowFn:  nowFn,
		memory: NewMemoryController(cfg.SandboxDir, nowFn),
		disk:   NewDiskController(cfg.SandboxDir, cfg.QuotaDir, nowFn),
	}
}

// Close stops all active fault hooks and cleans up temporary chaos files.
func (m *Manager) Close() {
	m.clearLatency()
	m.memory.Stop(false)
	m.disk.Stop()
}

// ApplyLatency sleeps for the configured fault delay +/- jitter if latency injection is active.
func (m *Manager) ApplyLatency(ctx context.Context) time.Duration {
	if m == nil {
		return 0
	}
	delay, jitter := m.currentLatency()
	if delay <= 0 {
		return 0
	}
	if jitter > 0 {
		delta := rand.Int64N(int64(jitter)*2+1) - int64(jitter)
		delay += time.Duration(delta)
		if delay < 0 {
			delay = 0
		}
	}
	if delay == 0 {
		return 0
	}
	start := time.Now()
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return time.Since(start)
	case <-timer.C:
		return time.Since(start)
	}
}

func (m *Manager) currentLatency() (time.Duration, time.Duration) {
	m.latMu.Lock()
	defer m.latMu.Unlock()
	if !m.latActive {
		return 0, 0
	}
	if !m.nowFn().Before(m.latExpires) {
		m.latActive = false
		m.latDelay = 0
		m.latJitter = 0
		m.latExpires = time.Time{}
		return 0, 0
	}
	return m.latDelay, m.latJitter
}

func (m *Manager) setLatency(delayMS, jitterMS int64, ttl time.Duration) error {
	if delayMS < 0 || delayMS > 60000 {
		return fmt.Errorf("delay_ms must be in [0, 60000], got %d", delayMS)
	}
	if jitterMS < 0 || jitterMS > 10000 {
		return fmt.Errorf("jitter_ms must be in [0, 10000], got %d", jitterMS)
	}

	m.latMu.Lock()
	defer m.latMu.Unlock()
	if m.latTimer != nil {
		m.latTimer.Stop()
	}
	m.latGen++
	gen := m.latGen
	m.latActive = true
	m.latDelay = time.Duration(delayMS) * time.Millisecond
	m.latJitter = time.Duration(jitterMS) * time.Millisecond
	m.latExpires = m.nowFn().Add(ttl)
	m.latTimer = time.AfterFunc(ttl, func() {
		m.latMu.Lock()
		defer m.latMu.Unlock()
		if m.latGen == gen {
			m.latActive = false
			m.latDelay = 0
			m.latJitter = 0
			m.latExpires = time.Time{}
			m.latTimer = nil
		}
	})
	return nil
}

func (m *Manager) clearLatency() {
	m.latMu.Lock()
	defer m.latMu.Unlock()
	if m.latTimer != nil {
		m.latTimer.Stop()
		m.latTimer = nil
	}
	m.latGen++
	m.latActive = false
	m.latDelay = 0
	m.latJitter = 0
	m.latExpires = time.Time{}
}

// State returns the consolidated status across all chaos hooks.
func (m *Manager) State() StateResponse {
	m.latMu.Lock()
	if m.latActive && !m.nowFn().Before(m.latExpires) {
		m.latActive = false
		m.latDelay = 0
		m.latJitter = 0
		m.latExpires = time.Time{}
	}
	var latExp *time.Time
	if m.latActive && !m.latExpires.IsZero() {
		t := m.latExpires
		latExp = &t
	}
	lat := LatencyStatus{
		Active:    m.latActive,
		DelayMS:   m.latDelay.Milliseconds(),
		JitterMS:  m.latJitter.Milliseconds(),
		ExpiresAt: latExp,
	}
	m.latMu.Unlock()

	return StateResponse{
		Latency:    lat,
		MemoryLeak: m.memory.Status(),
		Disk:       m.disk.Status(),
	}
}

// Handler returns the HTTP router for the chaos control server.
func (m *Manager) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /chaos/state", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, m.State())
	})
	mux.HandleFunc("POST /chaos/latency", func(w http.ResponseWriter, r *http.Request) {
		var req LatencyRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		ttl, err := parseTTL(req.TTL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := m.setLatency(req.DelayMS, req.JitterMS, ttl); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusAccepted, m.State())
	})
	mux.HandleFunc("DELETE /chaos/latency", func(w http.ResponseWriter, _ *http.Request) {
		m.clearLatency()
		writeJSON(w, http.StatusOK, m.State())
	})
	mux.HandleFunc("POST /chaos/memory-leak", func(w http.ResponseWriter, r *http.Request) {
		var req MemoryLeakRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		ttl, err := parseTTL(req.TTL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := m.memory.Start(req.RateMiBS, req.Persist, ttl); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusAccepted, m.State())
	})
	mux.HandleFunc("DELETE /chaos/memory-leak", func(w http.ResponseWriter, _ *http.Request) {
		m.memory.Stop(true)
		writeJSON(w, http.StatusOK, m.State())
	})
	mux.HandleFunc("POST /chaos/disk", func(w http.ResponseWriter, r *http.Request) {
		var req DiskRequest
		if !decodeJSON(w, r, &req) {
			return
		}
		ttl, err := parseTTL(req.TTL)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := m.disk.Start(req.Phase, req.WriteMiBS, req.Fsync, ttl); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusAccepted, m.State())
	})
	mux.HandleFunc("DELETE /chaos/disk", func(w http.ResponseWriter, _ *http.Request) {
		m.disk.Stop()
		writeJSON(w, http.StatusOK, m.State())
	})
	return mux
}

func parseTTL(raw string) (time.Duration, error) {
	if raw == "" {
		return 0, fmt.Errorf("ttl is required")
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("invalid ttl %q: %w", raw, err)
	}
	if d <= 0 || d > MaxTTL {
		return 0, fmt.Errorf("ttl must be in (0, %s], got %s", MaxTTL, d)
	}
	return d, nil
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(io.LimitReader(r.Body, 64*1024))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
