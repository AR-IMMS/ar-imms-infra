package chaoshooks

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

const leakStateFileName = ".chaos-leak-state.json"

type leakPersistState struct {
	RateMiBS float64   `json:"rate_mib_s"`
	Deadline time.Time `json:"deadline"`
}

// MemoryStatus summarizes the current memory-leak fault state.
type MemoryStatus struct {
	Active         bool       `json:"active"`
	RateMiBS       float64    `json:"rate_mib_s,omitempty"`
	Persist        bool       `json:"persist,omitempty"`
	AllocatedBytes int64      `json:"allocated_bytes"`
	ExpiresAt      *time.Time `json:"expires_at,omitempty"`
}

// MemoryController allocates and retains page-touched memory at a configured MiB/s rate.
type MemoryController struct {
	sandboxDir string
	nowFn      func() time.Time

	mu        sync.Mutex
	active    bool
	rateMiBS  float64
	persist   bool
	expiresAt time.Time
	cancel    context.CancelFunc
	done      chan struct{}
	chunks    [][]byte
	allocByte atomic.Int64
}

// NewMemoryController creates a MemoryController and resumes any unexpired persisted leak.
func NewMemoryController(sandboxDir string, nowFn func() time.Time) *MemoryController {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	mc := &MemoryController{
		sandboxDir: sandboxDir,
		nowFn:      nowFn,
	}
	mc.resumeIfPersisted()
	return mc
}

func (mc *MemoryController) persistPath() string {
	if mc.sandboxDir == "" {
		return ""
	}
	return filepath.Join(mc.sandboxDir, leakStateFileName)
}

func (mc *MemoryController) resumeIfPersisted() {
	path := mc.persistPath()
	if path == "" {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	var st leakPersistState
	if err := json.Unmarshal(raw, &st); err != nil {
		_ = os.Remove(path)
		return
	}
	now := mc.nowFn()
	if !st.Deadline.After(now) || st.RateMiBS <= 0 {
		_ = os.Remove(path)
		return
	}
	remaining := st.Deadline.Sub(now)
	if remaining > MaxTTL {
		remaining = MaxTTL
	}
	log.Printf("edge-worker resuming persisted memory leak: rate_mib_s=%.2f remaining=%s", st.RateMiBS, remaining.Round(time.Second))
	_ = mc.Start(st.RateMiBS, true, remaining)
}

// Start begins progressive memory allocation until ttl elapses or Stop is called.
func (mc *MemoryController) Start(rateMiBS float64, persist bool, ttl time.Duration) error {
	if rateMiBS <= 0 || rateMiBS > 64 {
		return fmt.Errorf("rate_mib_s must be in (0, 64], got %v", rateMiBS)
	}
	if ttl <= 0 || ttl > MaxTTL {
		return fmt.Errorf("ttl must be in (0, %s], got %s", MaxTTL, ttl)
	}

	mc.mu.Lock()
	mc.stopLocked(false)

	deadline := mc.nowFn().Add(ttl)
	if persist {
		if path := mc.persistPath(); path != "" {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				mc.mu.Unlock()
				return fmt.Errorf("create persist dir: %w", err)
			}
			data, _ := json.Marshal(leakPersistState{RateMiBS: rateMiBS, Deadline: deadline})
			if err := os.WriteFile(path, data, 0o644); err != nil {
				mc.mu.Unlock()
				return fmt.Errorf("write persist state: %w", err)
			}
		}
	} else {
		mc.removePersistFile()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	mc.active = true
	mc.rateMiBS = rateMiBS
	mc.persist = persist
	mc.expiresAt = deadline
	mc.cancel = cancel
	mc.done = done
	mc.mu.Unlock()

	go mc.runLoop(ctx, done, rateMiBS, deadline)
	return nil
}

func (mc *MemoryController) runLoop(ctx context.Context, done chan struct{}, rateMiBS float64, deadline time.Time) {
	defer close(done)

	const step = 250 * time.Millisecond
	ticker := time.NewTicker(step)
	defer ticker.Stop()

	chunkBytes := int(rateMiBS * 1024 * 1024 / 4.0)
	if chunkBytes < 4096 {
		chunkBytes = 4096
	}

	var tickCount byte
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !mc.nowFn().Before(deadline) {
				mc.mu.Lock()
				mc.active = false
				mc.rateMiBS = 0
				mc.persist = false
				mc.expiresAt = time.Time{}
				mc.chunks = nil
				mc.allocByte.Store(0)
				mc.cancel = nil
				mc.removePersistFile()
				mc.mu.Unlock()
				runtime.GC()
				debug.FreeOSMemory()
				return
			}
			tickCount++
			buf := make([]byte, chunkBytes)
			// Touch every 4 KiB page so Linux/WSL2 RSS reflects real physical memory growth.
			for i := 0; i < len(buf); i += 4096 {
				buf[i] = tickCount
			}
			buf[len(buf)-1] = tickCount

			mc.mu.Lock()
			if mc.active {
				mc.chunks = append(mc.chunks, buf)
				mc.allocByte.Add(int64(len(buf)))
			}
			mc.mu.Unlock()
		}
	}
}

func (mc *MemoryController) removePersistFile() {
	if path := mc.persistPath(); path != "" {
		_ = os.Remove(path)
	}
}

// Stop halts any active memory leak, frees retained memory, and optionally deletes the persist file.
func (mc *MemoryController) Stop(removePersist bool) {
	mc.mu.Lock()
	mc.stopLocked(removePersist)
	mc.mu.Unlock()
	runtime.GC()
	debug.FreeOSMemory()
}

func (mc *MemoryController) stopLocked(removePersist bool) {
	cancel := mc.cancel
	done := mc.done
	mc.active = false
	mc.rateMiBS = 0
	mc.persist = false
	mc.expiresAt = time.Time{}
	mc.cancel = nil
	mc.done = nil
	mc.chunks = nil
	mc.allocByte.Store(0)
	if removePersist {
		mc.removePersistFile()
	}
	if cancel != nil {
		cancel()
		if done != nil {
			mc.mu.Unlock()
			<-done
			mc.mu.Lock()
		}
	}
}

// Status returns a snapshot of the memory leak controller state.
func (mc *MemoryController) Status() MemoryStatus {
	mc.mu.Lock()
	defer mc.mu.Unlock()
	var exp *time.Time
	if mc.active && !mc.expiresAt.IsZero() {
		t := mc.expiresAt
		exp = &t
	}
	return MemoryStatus{
		Active:         mc.active,
		RateMiBS:       mc.rateMiBS,
		Persist:        mc.persist,
		AllocatedBytes: mc.allocByte.Load(),
		ExpiresAt:      exp,
	}
}
