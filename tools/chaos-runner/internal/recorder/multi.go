package recorder

import (
	"context"
	"errors"
	"log"
	"strings"
)

// ConsoleRecorder logs concise experiment lifecycle progress to standard output/log.
type ConsoleRecorder struct{}

func (ConsoleRecorder) ExperimentStarted(_ context.Context, r *Record) error {
	log.Printf("[%s] started (mode=%s faults=%d targets=%s)",
		r.ExperimentID, r.Mode, len(r.Faults), strings.Join(r.TargetHosts, ","))
	return nil
}

func (ConsoleRecorder) FaultInjected(_ context.Context, r *Record, f *FaultRecord) error {
	log.Printf("[%s] injected fault=%s type=%s hosts=%s",
		r.ExperimentID, f.FaultID, f.FaultType, strings.Join(f.TargetHosts, ","))
	return nil
}

func (ConsoleRecorder) FaultReverted(_ context.Context, r *Record, f *FaultRecord) error {
	log.Printf("[%s] reverted fault=%s type=%s status=%s",
		r.ExperimentID, f.FaultID, f.FaultType, f.Status)
	return nil
}

func (ConsoleRecorder) ExperimentFinished(_ context.Context, r *Record) error {
	log.Printf("[%s] finished status=%s", r.ExperimentID, r.Status)
	return nil
}

func (ConsoleRecorder) Close() error { return nil }

// MultiRecorder fans out callbacks to all configured Recorders.
type MultiRecorder struct {
	sinks []Recorder
}

// NewMultiRecorder creates a fan-out Recorder ignoring nil sinks.
func NewMultiRecorder(sinks ...Recorder) *MultiRecorder {
	var active []Recorder
	for _, s := range sinks {
		if s != nil {
			active = append(active, s)
		}
	}
	return &MultiRecorder{sinks: active}
}

func (m *MultiRecorder) ExperimentStarted(ctx context.Context, r *Record) error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.ExperimentStarted(ctx, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiRecorder) FaultInjected(ctx context.Context, r *Record, f *FaultRecord) error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.FaultInjected(ctx, r, f); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiRecorder) FaultReverted(ctx context.Context, r *Record, f *FaultRecord) error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.FaultReverted(ctx, r, f); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiRecorder) ExperimentFinished(ctx context.Context, r *Record) error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.ExperimentFinished(ctx, r); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (m *MultiRecorder) Close() error {
	var errs []error
	for _, s := range m.sinks {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
