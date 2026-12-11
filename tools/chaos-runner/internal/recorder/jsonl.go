package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// JSONLRecorder persists run.json, events.jsonl, and ground-truth.jsonl inside runDir.
type JSONLRecorder struct {
	mu     sync.Mutex
	runDir string
	gtFile *os.File
	evFile *os.File
	closed bool
}

// NewJSONLRecorder creates runDir and opens ground-truth.jsonl and events.jsonl.
func NewJSONLRecorder(runDir string) (*JSONLRecorder, error) {
	if runDir == "" {
		return nil, errors.New("runDir is required")
	}
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return nil, fmt.Errorf("create run dir %s: %w", runDir, err)
	}
	gt, err := os.OpenFile(filepath.Join(runDir, "ground-truth.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open ground-truth.jsonl: %w", err)
	}
	ev, err := os.OpenFile(filepath.Join(runDir, "events.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		_ = gt.Close()
		return nil, fmt.Errorf("open events.jsonl: %w", err)
	}
	return &JSONLRecorder{
		runDir: runDir,
		gtFile: gt,
		evFile: ev,
	}, nil
}

// WriteManifest writes run.json atomically into runDir.
func (j *JSONLRecorder) WriteManifest(m RunManifest) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(j.runDir, "run.json"), append(raw, '\n'), 0o644)
}

func (j *JSONLRecorder) ExperimentStarted(_ context.Context, r *Record) error {
	return j.writeEvent(LifecycleEvent{
		At:           time.Now().UTC(),
		RunID:        r.RunID,
		ExperimentID: r.ExperimentID,
		ScenarioID:   r.ScenarioID,
		Variant:      r.Variant,
		Event:        "experiment_started",
	})
}

func (j *JSONLRecorder) FaultInjected(_ context.Context, r *Record, f *FaultRecord) error {
	return j.writeEvent(LifecycleEvent{
		At:           time.Now().UTC(),
		RunID:        r.RunID,
		ExperimentID: r.ExperimentID,
		ScenarioID:   r.ScenarioID,
		Variant:      r.Variant,
		Event:        "fault_injected",
		FaultID:      f.FaultID,
		FaultType:    f.FaultType,
	})
}

func (j *JSONLRecorder) FaultReverted(_ context.Context, r *Record, f *FaultRecord) error {
	return j.writeEvent(LifecycleEvent{
		At:           time.Now().UTC(),
		RunID:        r.RunID,
		ExperimentID: r.ExperimentID,
		ScenarioID:   r.ScenarioID,
		Variant:      r.Variant,
		Event:        "fault_reverted",
		FaultID:      f.FaultID,
		FaultType:    f.FaultType,
	})
}

func (j *JSONLRecorder) ExperimentFinished(_ context.Context, r *Record) error {
	if err := j.writeEvent(LifecycleEvent{
		At:           time.Now().UTC(),
		RunID:        r.RunID,
		ExperimentID: r.ExperimentID,
		ScenarioID:   r.ScenarioID,
		Variant:      r.Variant,
		Event:        "experiment_finished",
		Detail:       r.Status,
	}); err != nil {
		return err
	}

	sanitized := *r
	sanitized.SchemaVersion = SchemaVersion
	if len(r.CommandsExecuted) > 0 {
		cmds := make([]CommandAudit, len(r.CommandsExecuted))
		for i, c := range r.CommandsExecuted {
			cmds[i] = RedactCommandAudit(c)
		}
		sanitized.CommandsExecuted = cmds
	} else {
		sanitized.CommandsExecuted = []CommandAudit{}
	}
	if sanitized.Faults == nil {
		sanitized.Faults = []FaultRecord{}
	}
	if sanitized.TargetHosts == nil {
		sanitized.TargetHosts = []string{}
	}
	if sanitized.AffectedEntities == nil {
		sanitized.AffectedEntities = []EntityRef{}
	}
	if sanitized.ExpectedSymptoms == nil {
		sanitized.ExpectedSymptoms = []string{}
	}
	if sanitized.RemediableBy == nil {
		sanitized.RemediableBy = []string{}
	}
	if sanitized.SideEffects == nil {
		sanitized.SideEffects = []SideEffect{}
	}

	line, err := json.Marshal(sanitized)
	if err != nil {
		return fmt.Errorf("marshal ground-truth record: %w", err)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return errors.New("recorder is closed")
	}
	if _, err := j.gtFile.Write(append(line, '\n')); err != nil {
		return err
	}
	return j.gtFile.Sync()
}

func (j *JSONLRecorder) writeEvent(ev LifecycleEvent) error {
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	if _, err := j.evFile.Write(append(line, '\n')); err != nil {
		return err
	}
	return j.evFile.Sync()
}

func (j *JSONLRecorder) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed {
		return nil
	}
	j.closed = true
	var errs []error
	if j.gtFile != nil {
		_ = j.gtFile.Sync()
		if err := j.gtFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if j.evFile != nil {
		_ = j.evFile.Sync()
		if err := j.evFile.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
