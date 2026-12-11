package journal

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
)

// Outcome describes how a WAL handle concluded.
type Outcome string

const (
	OutcomeReverted          Outcome = "reverted"
	OutcomeRevertedByRecover Outcome = "reverted_by_recover"
	OutcomeRevertFailed      Outcome = "revert_failed"
)

// Journal is an fsync'd write-ahead log of active fault handles.
type Journal interface {
	Begin(h fault.Handle) error
	Update(h fault.Handle) error
	End(id string, outcome Outcome) error
	Pending() ([]fault.Handle, error)
	Compact() error
	Close() error
}

type walRecord struct {
	Op      string        `json:"op"`
	At      time.Time     `json:"at"`
	ID      string        `json:"id,omitempty"`
	Outcome Outcome       `json:"outcome,omitempty"`
	Handle  *fault.Handle `json:"handle,omitempty"`
}

// FileJournal implements Journal using an exclusive lock file and fsync'd wal.jsonl.
type FileJournal struct {
	mu       sync.Mutex
	stateDir string
	walPath  string
	lockPath string
	walFile  *os.File
	lockFile *os.File
	closed   bool
}

// Open initializes stateDir, acquires runner.lock, and opens wal.jsonl for appending.
func Open(stateDir string) (*FileJournal, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("state_dir is required")
	}
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return nil, fmt.Errorf("create state_dir %s: %w", stateDir, err)
	}

	lockPath := filepath.Join(stateDir, "runner.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open lock file %s: %w", lockPath, err)
	}
	if err := acquireFileLock(lf); err != nil {
		_ = lf.Close()
		return nil, err
	}

	walPath := filepath.Join(stateDir, "wal.jsonl")
	wf, err := os.OpenFile(walPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		releaseFileLock(lf)
		_ = lf.Close()
		return nil, fmt.Errorf("open wal %s: %w", walPath, err)
	}

	return &FileJournal{
		stateDir: stateDir,
		walPath:  walPath,
		lockPath: lockPath,
		walFile:  wf,
		lockFile: lf,
	}, nil
}

// Begin logs a handle before Inject mutates the target.
func (j *FileJournal) Begin(h fault.Handle) error {
	return j.append(walRecord{
		Op:     "begin",
		At:     time.Now().UTC(),
		ID:     h.ID,
		Handle: &h,
	})
}

// Update records a phase or state transition for an active handle.
func (j *FileJournal) Update(h fault.Handle) error {
	return j.append(walRecord{
		Op:     "update",
		At:     time.Now().UTC(),
		ID:     h.ID,
		Handle: &h,
	})
}

// End marks a handle as finished/reverted so recover no longer replays it.
func (j *FileJournal) End(id string, outcome Outcome) error {
	return j.append(walRecord{
		Op:      "end",
		At:      time.Now().UTC(),
		ID:      id,
		Outcome: outcome,
	})
}

func (j *FileJournal) append(rec walRecord) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return errors.New("journal is closed")
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return fmt.Errorf("marshal wal record: %w", err)
	}
	line = append(line, '\n')
	if _, err := j.walFile.Write(line); err != nil {
		return fmt.Errorf("write wal record: %w", err)
	}
	if err := j.walFile.Sync(); err != nil {
		return fmt.Errorf("fsync wal: %w", err)
	}
	return nil
}

// Pending replays wal.jsonl and returns handles begun without a matching End record.
// A partial/torn final line (from a crash mid-write) is tolerated and skipped.
func (j *FileJournal) Pending() ([]fault.Handle, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	return readPendingLocked(j.walPath)
}

func readPendingLocked(walPath string) ([]fault.Handle, error) {
	f, err := os.Open(walPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open wal for pending scan: %w", err)
	}
	defer f.Close()

	var lines []string
	reader := bufio.NewReader(f)
	for {
		line, readErr := reader.ReadString('\n')
		if len(line) > 0 {
			lines = append(lines, line)
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("read wal: %w", readErr)
		}
	}

	active := make(map[string]fault.Handle)
	order := make([]string, 0)

	for i, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" {
			continue
		}
		var rec walRecord
		if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
			if i == len(lines)-1 {
				log.Printf("journal: ignoring torn final WAL line: %v", err)
				break
			}
			return nil, fmt.Errorf("corrupt WAL line %d: %w", i+1, err)
		}
		switch rec.Op {
		case "begin":
			if rec.Handle == nil {
				continue
			}
			if _, exists := active[rec.Handle.ID]; !exists {
				order = append(order, rec.Handle.ID)
			}
			active[rec.Handle.ID] = *rec.Handle
		case "update":
			if rec.Handle == nil {
				continue
			}
			if _, exists := active[rec.Handle.ID]; !exists {
				order = append(order, rec.Handle.ID)
			}
			active[rec.Handle.ID] = *rec.Handle
		case "end":
			delete(active, rec.ID)
		}
	}

	out := make([]fault.Handle, 0, len(active))
	for _, id := range order {
		if h, ok := active[id]; ok {
			out = append(out, h)
		}
	}
	return out, nil
}

// Compact rewrites wal.jsonl atomically to retain only currently pending handles.
func (j *FileJournal) Compact() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return errors.New("journal is closed")
	}

	pending, err := readPendingLocked(j.walPath)
	if err != nil {
		return err
	}

	tmpPath := j.walPath + ".tmp"
	tf, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return fmt.Errorf("create compact wal temp: %w", err)
	}
	for _, h := range pending {
		rec := walRecord{
			Op:     "begin",
			At:     time.Now().UTC(),
			ID:     h.ID,
			Handle: &h,
		}
		line, err := json.Marshal(rec)
		if err != nil {
			_ = tf.Close()
			_ = os.Remove(tmpPath)
			return err
		}
		if _, err := tf.Write(append(line, '\n')); err != nil {
			_ = tf.Close()
			_ = os.Remove(tmpPath)
			return err
		}
	}
	if err := tf.Sync(); err != nil {
		_ = tf.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tf.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	if err := j.walFile.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, j.walPath); err != nil {
		return fmt.Errorf("replace wal: %w", err)
	}
	wf, err := os.OpenFile(j.walPath, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	j.walFile = wf
	return nil
}

// Close flushes and closes the WAL and releases runner.lock.
func (j *FileJournal) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	var errs []error
	if j.walFile != nil {
		_ = j.walFile.Sync()
		if err := j.walFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if j.lockFile != nil {
		releaseFileLock(j.lockFile)
		if err := j.lockFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
