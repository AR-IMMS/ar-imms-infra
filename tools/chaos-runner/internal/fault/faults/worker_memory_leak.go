package faults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// WorkerMemoryLeak triggers progressive memory allocation on edge-worker until OOMKill/restart.
type WorkerMemoryLeak struct{}

type memoryLeakState struct {
	ContainerID      string    `json:"container_id,omitempty"`
	ChaosURL         string    `json:"chaos_url"`
	BaseRestartCount int       `json:"base_restart_count"`
	InjectedAt       time.Time `json:"injected_at"`
}

func (WorkerMemoryLeak) Type() string  { return "worker_memory_leak" }
func (WorkerMemoryLeak) Scope() string { return fault.ScopeAppHook }

func (WorkerMemoryLeak) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("worker_memory_leak requires target.kind=container, got %q", target.Kind)
	}
	if strings.TrimSpace(target.Endpoints["chaos"]) == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", target.Name)
	}
	rate, ok := fault.ParamFloat(params, "rate_mib_s", 0)
	if !ok || rate <= 0 || rate > 64 {
		return fmt.Errorf("rate_mib_s must be in (0, 64], got %v", params["rate_mib_s"])
	}
	return nil
}

func (WorkerMemoryLeak) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	rate, _ := fault.ParamFloat(params, "rate_mib_s", 2)
	persist, _ := fault.ParamBool(params, "persist", true)
	base := strings.TrimRight(target.Endpoints["chaos"], "/")
	return []fault.PlannedAction{
		{
			Driver:      "http",
			Host:        target.Host,
			Description: fmt.Sprintf("trigger %.2f MiB/s memory leak on %s (persist=%v)", rate, target.Name, persist),
			Method:      http.MethodPost,
			URL:         base + "/chaos/memory-leak",
		},
	}, nil
}

func (WorkerMemoryLeak) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	base := strings.TrimRight(h.Target.Endpoints["chaos"], "/")
	if base == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", h.Target.Name)
	}
	var cid string
	var baseRestarts int
	if h.Target.Resolve != nil && env.Docker(h.Target.Host) != nil {
		if id, err := resolveContainerID(ctx, env, &h.Target); err == nil {
			cid = id
			if info, err := env.Docker(h.Target.Host).Inspect(ctx, id); err == nil {
				baseRestarts = info.RestartCount
			}
		}
	}
	raw, err := encodeState(memoryLeakState{
		ContainerID:      cid,
		ChaosURL:         base,
		BaseRestartCount: baseRestarts,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (WorkerMemoryLeak) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st memoryLeakState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return errors.New("worker_memory_leak: missing captured state")
	}
	rate, _ := fault.ParamFloat(h.Params, "rate_mib_s", 2)
	persist, _ := fault.ParamBool(h.Params, "persist", true)
	ttl := fault.RemainingTTL(env, h)

	st.InjectedAt = env.Clock().Now()
	if raw, err := encodeState(st); err == nil {
		h.State = raw
	}

	_, err = doHTTPJSON(ctx, env, h.Target.Host, http.MethodPost, st.ChaosURL+"/chaos/memory-leak", map[string]any{
		"rate_mib_s": rate,
		"persist":    persist,
		"ttl":        ttl,
	}, nil)
	return err
}

func (WorkerMemoryLeak) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st memoryLeakState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok {
		return fault.Evidence{}, errors.New("worker_memory_leak: missing captured state")
	}
	dk := env.Docker(h.Target.Host)
	if dk == nil || st.ContainerID == "" {
		return fault.Evidence{}, fault.ErrNotYet
	}

	since := st.InjectedAt
	if since.IsZero() {
		since = h.CreatedAt
	}
	until := env.Clock().Now().Add(time.Second)

	events, evErr := dk.Events(ctx, st.ContainerID, since, until, "oom", "die")
	info, insErr := dk.Inspect(ctx, st.ContainerID)

	var oomCount, exit137Count int
	if evErr == nil {
		for _, ev := range events {
			if ev.Action == "oom" {
				oomCount++
			}
			if ev.Action == "die" && ev.ExitCode == "137" {
				exit137Count++
			}
		}
	}

	restartDelta := 0
	if insErr == nil {
		restartDelta = info.RestartCount - st.BaseRestartCount
	}

	// On Docker Desktop WSL2, `docker events` may emit die(exitCode=137) + RestartCount++ without `oom`.
	if oomCount == 0 && exit137Count == 0 && restartDelta <= 0 {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"oom_events":          oomCount,
			"exit_137_events":     exit137Count,
			"restart_count_delta": restartDelta,
		},
	}, nil
}

func (WorkerMemoryLeak) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st memoryLeakState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return nil
	}
	status, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodDelete, st.ChaosURL+"/chaos/memory-leak", nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

func (WorkerMemoryLeak) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
