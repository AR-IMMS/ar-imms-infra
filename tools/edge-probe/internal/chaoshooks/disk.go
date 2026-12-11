package chaoshooks

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	diskPhaseIO   = "io"
	diskPhaseFill = "fill"

	maxIORotateBytes = 64 * 1024 * 1024
)

// DiskStatus summarizes active disk pressure metrics.
type DiskStatus struct {
	Active       bool       `json:"active"`
	Phase        string     `json:"phase,omitempty"`
	WriteMiBS    float64    `json:"write_mib_s,omitempty"`
	Fsync        bool       `json:"fsync,omitempty"`
	Writes       int64      `json:"writes"`
	BytesWritten int64      `json:"bytes_written"`
	FsyncP99MS   float64    `json:"fsync_p99_ms"`
	ENOSPCError  int64      `json:"enospc_errors"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
}

// ValidateSubpath ensures rel stays strictly beneath root without path traversal.
func ValidateSubpath(root, rel string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("sandbox root is not configured")
	}
	if strings.TrimSpace(rel) == "" || filepath.IsAbs(rel) {
		return "", fmt.Errorf("invalid relative path %q", rel)
	}
	absRoot, err := filepath.Abs(filepath.Clean(root))
	if err != nil {
		return "", err
	}
	joined := filepath.Clean(filepath.Join(absRoot, rel))
	relCheck, err := filepath.Rel(absRoot, joined)
	if err != nil {
		return "", err
	}
	if relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes root %q", rel, root)
	}
	return joined, nil
}

// DiskController injects sandboxed disk I/O pressure or quota tmpfs exhaustion.
type DiskController struct {
	sandboxDir string
	quotaDir   string
	nowFn      func() time.Time

	mu        sync.Mutex
	active    bool
	phase     string
	writeMiBS float64
	fsync     bool
	expiresAt time.Time
	cancel    context.CancelFunc
	done      chan struct{}

	writes       atomic.Int64
	bytesWritten atomic.Int64
	enospcErrors atomic.Int64

	fsyncMu      sync.Mutex
	fsyncSamples []float64
}

// NewDiskController constructs a DiskController bounded to sandboxDir and quotaDir.
func NewDiskController(sandboxDir, quotaDir string, nowFn func() time.Time) *DiskController {
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &DiskController{
		sandboxDir: sandboxDir,
		quotaDir:   quotaDir,
		nowFn:      nowFn,
	}
}

// Start launches either "io" (fsync-heavy volume writes) or "fill" (quota tmpfs ENOSPC).
func (dc *DiskController) Start(phase string, writeMiBS float64, fsync bool, ttl time.Duration) error {
	switch phase {
	case diskPhaseIO:
		if dc.sandboxDir == "" {
			return errors.New("sandbox dir is not configured for disk io phase")
		}
		if writeMiBS <= 0 || writeMiBS > 512 {
			return fmt.Errorf("write_mib_s must be in (0, 512], got %v", writeMiBS)
		}
	case diskPhaseFill:
		if dc.quotaDir == "" {
			return errors.New("quota dir is not configured for disk fill phase")
		}
	default:
		return fmt.Errorf("invalid disk phase %q: must be io or fill", phase)
	}
	if ttl <= 0 || ttl > MaxTTL {
		return fmt.Errorf("ttl must be in (0, %s], got %s", MaxTTL, ttl)
	}

	dc.mu.Lock()
	dc.stopLocked(true)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	deadline := dc.nowFn().Add(ttl)

	dc.active = true
	dc.phase = phase
	dc.writeMiBS = writeMiBS
	dc.fsync = fsync
	dc.expiresAt = deadline
	dc.cancel = cancel
	dc.done = done
	dc.writes.Store(0)
	dc.bytesWritten.Store(0)
	dc.enospcErrors.Store(0)
	dc.fsyncMu.Lock()
	dc.fsyncSamples = nil
	dc.fsyncMu.Unlock()
	dc.mu.Unlock()

	if phase == diskPhaseIO {
		go dc.runIOLoop(ctx, done, writeMiBS, fsync, deadline)
	} else {
		go dc.runFillLoop(ctx, done, deadline)
	}
	return nil
}

func (dc *DiskController) runIOLoop(ctx context.Context, done chan struct{}, writeMiBS float64, fsync bool, deadline time.Time) {
	defer close(done)

	target, err := ValidateSubpath(dc.sandboxDir, "chaos-io.dat")
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(target), 0o755)
	f, err := os.OpenFile(target, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	defer func() {
		_ = f.Close()
		_ = os.Remove(target)
	}()

	const blockSize = 256 * 1024
	buf := make([]byte, blockSize)
	for i := range buf {
		buf[i] = byte(i)
	}
	interval := time.Duration(float64(time.Second) * (float64(blockSize) / (writeMiBS * 1024 * 1024)))
	if interval < 2*time.Millisecond {
		interval = 2 * time.Millisecond
	}

	var offset int64
	for {
		if ctx.Err() != nil || !dc.nowFn().Before(deadline) {
			dc.markInactive()
			return
		}
		n, writeErr := f.Write(buf)
		if writeErr != nil {
			if isNoSpace(writeErr) {
				dc.enospcErrors.Add(1)
			}
			offset = 0
			_, _ = f.Seek(0, 0)
			_ = f.Truncate(0)
		} else {
			dc.writes.Add(1)
			dc.bytesWritten.Add(int64(n))
			offset += int64(n)
			if fsync {
				start := time.Now()
				_ = f.Sync()
				dc.recordFsync(float64(time.Since(start).Microseconds()) / 1000.0)
			}
			if offset >= maxIORotateBytes {
				offset = 0
				_, _ = f.Seek(0, 0)
				_ = f.Truncate(0)
			}
		}

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (dc *DiskController) runFillLoop(ctx context.Context, done chan struct{}, deadline time.Time) {
	defer close(done)
	defer dc.cleanupFillFiles()

	_ = os.MkdirAll(dc.quotaDir, 0o755)
	bigBuf := make([]byte, 256*1024)
	smallBuf := make([]byte, 4096)

	fileIdx := 0
	for {
		if ctx.Err() != nil || !dc.nowFn().Before(deadline) {
			dc.markInactive()
			return
		}
		name := fmt.Sprintf("chaos-fill-%03d.dat", fileIdx)
		target, err := ValidateSubpath(dc.quotaDir, name)
		if err != nil {
			dc.markInactive()
			return
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			if isNoSpace(err) {
				dc.enospcErrors.Add(1)
			}
		} else {
			// Fill with 256 KiB chunks first, then 4 KiB tail chunks to saturate quota completely.
			for _, chunk := range [][]byte{bigBuf, smallBuf} {
				for ctx.Err() == nil && dc.nowFn().Before(deadline) {
					n, wErr := f.Write(chunk)
					if n > 0 {
						dc.writes.Add(1)
						dc.bytesWritten.Add(int64(n))
					}
					if wErr != nil {
						if isNoSpace(wErr) {
							dc.enospcErrors.Add(1)
						}
						break
					}
				}
			}
			_ = f.Close()
			fileIdx = (fileIdx + 1) % 8
		}

		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (dc *DiskController) markInactive() {
	dc.mu.Lock()
	dc.active = false
	dc.phase = ""
	dc.expiresAt = time.Time{}
	dc.cancel = nil
	dc.mu.Unlock()
}

func (dc *DiskController) recordFsync(ms float64) {
	dc.fsyncMu.Lock()
	defer dc.fsyncMu.Unlock()
	if len(dc.fsyncSamples) >= 128 {
		copy(dc.fsyncSamples, dc.fsyncSamples[1:])
		dc.fsyncSamples[len(dc.fsyncSamples)-1] = ms
		return
	}
	dc.fsyncSamples = append(dc.fsyncSamples, ms)
}

func (dc *DiskController) fsyncP99() float64 {
	dc.fsyncMu.Lock()
	defer dc.fsyncMu.Unlock()
	if len(dc.fsyncSamples) == 0 {
		return 0
	}
	cp := make([]float64, len(dc.fsyncSamples))
	copy(cp, dc.fsyncSamples)
	sort.Float64s(cp)
	idx := int(math.Ceil(0.99*float64(len(cp)))) - 1
	if idx < 0 {
		idx = 0
	}
	return cp[idx]
}

// Stop halts any active disk pressure task and removes created chaos files.
func (dc *DiskController) Stop() {
	dc.mu.Lock()
	dc.stopLocked(true)
	dc.mu.Unlock()
}

func (dc *DiskController) stopLocked(cleanup bool) {
	cancel := dc.cancel
	done := dc.done
	dc.active = false
	dc.phase = ""
	dc.writeMiBS = 0
	dc.fsync = false
	dc.expiresAt = time.Time{}
	dc.cancel = nil
	dc.done = nil
	if cancel != nil {
		cancel()
		if done != nil {
			dc.mu.Unlock()
			<-done
			dc.mu.Lock()
		}
	}
	if cleanup {
		dc.cleanupIOFile()
		dc.cleanupFillFiles()
	}
}

func (dc *DiskController) cleanupIOFile() {
	if dc.sandboxDir == "" {
		return
	}
	if target, err := ValidateSubpath(dc.sandboxDir, "chaos-io.dat"); err == nil {
		_ = os.Remove(target)
	}
}

func (dc *DiskController) cleanupFillFiles() {
	if dc.quotaDir == "" {
		return
	}
	matches, err := filepath.Glob(filepath.Join(dc.quotaDir, "chaos-fill-*.dat"))
	if err != nil {
		return
	}
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

// Status returns a snapshot of disk pressure metrics.
func (dc *DiskController) Status() DiskStatus {
	dc.mu.Lock()
	defer dc.mu.Unlock()
	var exp *time.Time
	if dc.active && !dc.expiresAt.IsZero() {
		t := dc.expiresAt
		exp = &t
	}
	return DiskStatus{
		Active:       dc.active,
		Phase:        dc.phase,
		WriteMiBS:    dc.writeMiBS,
		Fsync:        dc.fsync,
		Writes:       dc.writes.Load(),
		BytesWritten: dc.bytesWritten.Load(),
		FsyncP99MS:   dc.fsyncP99(),
		ENOSPCError:  dc.enospcErrors.Load(),
		ExpiresAt:    exp,
	}
}

func isNoSpace(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ENOSPC) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no space left") || strings.Contains(msg, "enospc")
}

// OrderJournal appends and fsyncs a lightweight order WAL entry inside the sandbox/quota dirs.
type OrderJournal struct {
	mu         sync.Mutex
	sandboxDir string
	quotaDir   string
}

// NewOrderJournal constructs an OrderJournal when sandboxDir or quotaDir is configured.
func NewOrderJournal(sandboxDir, quotaDir string) *OrderJournal {
	return &OrderJournal{
		sandboxDir: sandboxDir,
		quotaDir:   quotaDir,
	}
}

// Append writes a small fsync'd journal line to sandboxDir and (if configured) quotaDir.
func (j *OrderJournal) Append(line []byte) error {
	if j == nil || (j.sandboxDir == "" && j.quotaDir == "") {
		return nil
	}
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.sandboxDir != "" {
		if err := appendRotating(j.sandboxDir, "order-journal.log", line, 1024*1024, true); err != nil {
			return fmt.Errorf("sandbox journal write: %w", err)
		}
	}
	if j.quotaDir != "" {
		// Keep baseline WAL tiny (<64 KiB) so it never fills the 8 MiB quota on its own,
		// while still surfacing genuine kernel ENOSPC when disk_pressure fill saturates quotaDir.
		if err := appendRotating(j.quotaDir, "order-wal.log", line, 64*1024, false); err != nil {
			return fmt.Errorf("quota wal write: %w", err)
		}
	}
	return nil
}

func appendRotating(dir, name string, line []byte, maxBytes int64, fsync bool) error {
	target, err := ValidateSubpath(dir, name)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	if info, err := os.Stat(target); err == nil && info.Size() >= maxBytes {
		_ = os.Remove(target)
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()

	if _, err := f.Write(line); err != nil {
		return err
	}
	if fsync {
		if err := f.Sync(); err != nil {
			return err
		}
	}
	return nil
}
