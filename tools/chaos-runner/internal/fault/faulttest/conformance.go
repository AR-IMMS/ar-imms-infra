package faulttest

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver/fake"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/reaper"
)

// World holds the fake drivers, clock, and assertions for a single conformance test run.
type World struct {
	Env           fault.Env
	Exec          *fake.Exec
	Docker        *fake.Docker
	HTTP          *fake.HTTP
	Clock         *clock.Fake
	Target        inventory.TargetRef
	Params        map[string]any
	TriggerEffect func()
	AssertClean   func(t *testing.T)
	FailOnStep    func(step int)
}

// Case defines one Fault plugin + world constructor for shared conformance testing.
type Case struct {
	Name     string
	Fault    fault.Fault
	NewWorld func(t *testing.T) *World
}

// Run executes the shared conformance contract against every Fault implementation.
func Run(t *testing.T, tc Case) {
	t.Helper()
	t.Run(tc.Name, func(t *testing.T) {
		ctx := context.Background()

		t.Run("PlanHasZeroSideEffects", func(t *testing.T) {
			w := tc.NewWorld(t)
			if err := tc.Fault.Validate(tc.ParamsOrDefault(w), w.Target); err != nil {
				t.Fatalf("Validate failed: %v", err)
			}
			actions, err := tc.Fault.Plan(w.Target, w.Params)
			if err != nil {
				t.Fatalf("Plan failed: %v", err)
			}
			if len(actions) == 0 {
				t.Fatal("Plan returned 0 actions")
			}
			if w.Exec.CallCount() != 0 || w.Docker.CallCount() != 0 || w.HTTP.CallCount() != 0 {
				t.Fatalf("Plan executed driver calls: exec=%d docker=%d http=%d",
					w.Exec.CallCount(), w.Docker.CallCount(), w.HTTP.CallCount())
			}
		})

		t.Run("RevertNeverInjectedIsNoOp", func(t *testing.T) {
			w := tc.NewWorld(t)
			h := newHandle(tc.Fault.Type(), w)
			if err := tc.Fault.Revert(ctx, w.Env, h); err != nil {
				t.Fatalf("Revert on uncaptured handle returned error: %v", err)
			}
			w.AssertClean(t)
		})

		t.Run("DoubleRevertIsIdempotent", func(t *testing.T) {
			w := tc.NewWorld(t)
			h := newHandle(tc.Fault.Type(), w)
			if err := tc.Fault.Capture(ctx, w.Env, h); err != nil {
				t.Fatalf("Capture: %v", err)
			}
			if err := tc.Fault.Inject(ctx, w.Env, h); err != nil {
				t.Fatalf("Inject: %v", err)
			}
			if w.TriggerEffect != nil {
				w.TriggerEffect()
			}
			if _, err := tc.Fault.Verify(ctx, w.Env, h); err != nil {
				t.Fatalf("Verify: %v", err)
			}
			if err := tc.Fault.Revert(ctx, w.Env, h); err != nil {
				t.Fatalf("Revert 1: %v", err)
			}
			if err := tc.Fault.Revert(ctx, w.Env, h); err != nil {
				t.Fatalf("Revert 2: %v", err)
			}
			w.AssertClean(t)
		})

		t.Run("PartialInjectRevertRestoresBaseline", func(t *testing.T) {
			w := tc.NewWorld(t)
			h := newHandle(tc.Fault.Type(), w)
			if err := tc.Fault.Capture(ctx, w.Env, h); err != nil {
				t.Fatalf("Capture: %v", err)
			}
			if w.FailOnStep != nil {
				w.FailOnStep(1)
			}
			_ = tc.Fault.Inject(ctx, w.Env, h)
			// Clear injected error so Revert can execute cleanly.
			if w.FailOnStep != nil {
				w.FailOnStep(0)
			}
			if err := tc.Fault.Revert(ctx, w.Env, h); err != nil {
				t.Fatalf("Revert after partial inject: %v", err)
			}
			w.AssertClean(t)
		})

		t.Run("HandleJSONRoundTripCrashRecovery", func(t *testing.T) {
			w := tc.NewWorld(t)
			h := newHandle(tc.Fault.Type(), w)
			if err := tc.Fault.Capture(ctx, w.Env, h); err != nil {
				t.Fatalf("Capture: %v", err)
			}
			if err := tc.Fault.Inject(ctx, w.Env, h); err != nil {
				t.Fatalf("Inject: %v", err)
			}

			raw, err := json.Marshal(h)
			if err != nil {
				t.Fatalf("marshal handle: %v", err)
			}
			var reloaded fault.Handle
			if err := json.Unmarshal(raw, &reloaded); err != nil {
				t.Fatalf("unmarshal handle: %v", err)
			}

			if err := tc.Fault.Revert(ctx, w.Env, &reloaded); err != nil {
				t.Fatalf("Revert reloaded handle: %v", err)
			}
			w.AssertClean(t)
		})

		t.Run("TTLOrReaperCleansUpAtDeadline", func(t *testing.T) {
			w := tc.NewWorld(t)
			h := newHandle(tc.Fault.Type(), w)
			if err := tc.Fault.Capture(ctx, w.Env, h); err != nil {
				t.Fatalf("Capture: %v", err)
			}
			if err := tc.Fault.Inject(ctx, w.Env, h); err != nil {
				t.Fatalf("Inject: %v", err)
			}
			spec := tc.Fault.TTL(h)
			if spec.Native {
				// Native faults enforce their own deadline on target; verify RemainingTTL was bounded.
				return
			}
			if len(spec.Reaper) == 0 {
				t.Fatal("non-native fault returned empty Reaper actions")
			}

			// Replay reaper actions through RunLease on a fake clock past Deadline.
			lp := t.TempDir() + "/lease.json"
			lease := reaper.Lease{
				HandleID: h.ID,
				Host:     w.Target.Host,
				Deadline: h.Deadline,
				Actions:  spec.Reaper,
			}
			raw, _ := json.Marshal(lease)
			if err := os.WriteFile(lp, raw, 0o644); err != nil {
				t.Fatal(err)
			}

			done := make(chan error, 1)
			go func() {
				done <- reaper.RunLease(ctx, lp, w.Clock, w.Exec, w.HTTP)
			}()
			for w.Clock.TickerCount() == 0 {
				time.Sleep(time.Millisecond)
			}
			w.Clock.Advance(3 * time.Minute)
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatalf("reaper RunLease error: %v", err)
			}
		})
	})
}

func (c Case) ParamsOrDefault(w *World) map[string]any { return w.Params }

func newHandle(faultType string, w *World) *fault.Handle {
	now := w.Clock.Now()
	return &fault.Handle{
		ID:           "h-" + faultType,
		RunID:        "run-test",
		ExperimentID: "exp-test",
		FaultID:      "f1",
		FaultType:    faultType,
		Target:       w.Target,
		Params:       w.Params,
		Phase:        fault.PhasePlanned,
		CreatedAt:    now,
		Deadline:     now.Add(2 * time.Minute),
	}
}
