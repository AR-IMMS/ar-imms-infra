package faults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// WorkerLatency injects downstream processing delay via edge-worker's chaos hook.
type WorkerLatency struct{}

type workerLatencyState struct {
	ChaosURL string `json:"chaos_url"`
}

func (WorkerLatency) Type() string  { return "worker_latency" }
func (WorkerLatency) Scope() string { return fault.ScopeAppHook }

func (WorkerLatency) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("worker_latency requires target.kind=container, got %q", target.Kind)
	}
	if strings.TrimSpace(target.Endpoints["chaos"]) == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", target.Name)
	}
	delay, ok := fault.ParamInt(params, "delay_ms", 0)
	if !ok || delay <= 0 || delay > 60000 {
		return fmt.Errorf("delay_ms must be in (0, 60000], got %v", params["delay_ms"])
	}
	return nil
}

func (WorkerLatency) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	delay, _ := fault.ParamInt(params, "delay_ms", 1500)
	base := strings.TrimRight(target.Endpoints["chaos"], "/")
	return []fault.PlannedAction{
		{
			Driver:      "http",
			Host:        target.Host,
			Description: fmt.Sprintf("inject %dms latency on %s", delay, target.Name),
			Method:      http.MethodPost,
			URL:         base + "/chaos/latency",
		},
	}, nil
}

func (WorkerLatency) Capture(_ context.Context, _ fault.Env, h *fault.Handle) error {
	base := strings.TrimRight(h.Target.Endpoints["chaos"], "/")
	if base == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", h.Target.Name)
	}
	raw, err := encodeState(workerLatencyState{ChaosURL: base})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (WorkerLatency) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st workerLatencyState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return errors.New("worker_latency: missing captured state")
	}
	delay, _ := fault.ParamInt(h.Params, "delay_ms", 1500)
	jitter, _ := fault.ParamInt(h.Params, "jitter_ms", 0)
	ttl := fault.RemainingTTL(env, h)

	_, err = doHTTPJSON(ctx, env, h.Target.Host, http.MethodPost, st.ChaosURL+"/chaos/latency", map[string]any{
		"delay_ms":  delay,
		"jitter_ms": jitter,
		"ttl":       ttl,
	}, nil)
	return err
}

func (WorkerLatency) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st workerLatencyState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return fault.Evidence{}, errors.New("worker_latency: missing captured state")
	}
	var resp struct {
		Latency struct {
			Active   bool  `json:"active"`
			DelayMS  int64 `json:"delay_ms"`
			JitterMS int64 `json:"jitter_ms"`
		} `json:"latency"`
	}
	if _, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodGet, st.ChaosURL+"/chaos/state", nil, &resp); err != nil {
		return fault.Evidence{}, err
	}
	if !resp.Latency.Active {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"delay_ms":  resp.Latency.DelayMS,
			"jitter_ms": resp.Latency.JitterMS,
		},
	}, nil
}

func (WorkerLatency) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st workerLatencyState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return nil
	}
	status, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodDelete, st.ChaosURL+"/chaos/latency", nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

func (WorkerLatency) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
