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

// LoadProfile dynamically updates edge-loadgen's traffic profile and restores the prior profile on revert.
type LoadProfile struct{}

type loadProfileState struct {
	ControlURL  string         `json:"control_url"`
	OrigProfile map[string]any `json:"orig_profile,omitempty"`
}

func (LoadProfile) Type() string  { return "load_profile" }
func (LoadProfile) Scope() string { return fault.ScopeAppHook }

func (LoadProfile) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("load_profile requires target.kind=container, got %q", target.Kind)
	}
	if strings.TrimSpace(target.Endpoints["control"]) == "" {
		return fmt.Errorf("target %q missing endpoints.control", target.Name)
	}
	shape, _ := fault.ParamString(params, "shape", "")
	if shape != "constant" && shape != "sine" && shape != "spike" {
		return fmt.Errorf("invalid load_profile shape %q", shape)
	}
	rps, ok := fault.ParamFloat(params, "base_rps", 0)
	if !ok || rps <= 0 {
		return fmt.Errorf("base_rps must be > 0, got %v", params["base_rps"])
	}
	return nil
}

func (LoadProfile) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	shape, _ := fault.ParamString(params, "shape", "constant")
	rps, _ := fault.ParamFloat(params, "base_rps", 4)
	base := strings.TrimRight(target.Endpoints["control"], "/")
	return []fault.PlannedAction{{
		Driver:      "http",
		Host:        target.Host,
		Description: fmt.Sprintf("set loadgen profile shape=%s base_rps=%.1f on %s", shape, rps, target.Name),
		Method:      http.MethodPut,
		URL:         base + "/control/profile",
	}}, nil
}

func (LoadProfile) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	base := strings.TrimRight(h.Target.Endpoints["control"], "/")
	if base == "" {
		return fmt.Errorf("target %q missing endpoints.control", h.Target.Name)
	}
	var current struct {
		Active map[string]any `json:"active"`
	}
	_, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodGet, base+"/control/profile", nil, &current)
	if err != nil {
		return err
	}
	raw, err := encodeState(loadProfileState{
		ControlURL:  base,
		OrigProfile: current.Active,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (LoadProfile) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st loadProfileState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ControlURL == "" {
		return errors.New("load_profile: missing captured state")
	}
	shape, _ := fault.ParamString(h.Params, "shape", "constant")
	baseRPS, _ := fault.ParamFloat(h.Params, "base_rps", 4)
	ampRPS, _ := fault.ParamFloat(h.Params, "amplitude_rps", 0)
	periodSec, _ := fault.ParamFloat(h.Params, "period_sec", 0)
	conc, _ := fault.ParamInt(h.Params, "concurrency", 4)
	failRate, _ := fault.ParamFloat(h.Params, "fail_rate", 0.05)
	pingRatio, _ := fault.ParamFloat(h.Params, "ping_ratio", 0)
	seed, _ := fault.ParamInt(h.Params, "seed", 0)

	payload := map[string]any{
		"shape":         shape,
		"base_rps":      baseRPS,
		"amplitude_rps": ampRPS,
		"period_sec":    periodSec,
		"concurrency":   conc,
		"fail_rate":     failRate,
		"ping_ratio":    pingRatio,
		"seed":          seed,
		"ttl":           fault.RemainingTTL(env, h),
	}
	_, err = doHTTPJSON(ctx, env, h.Target.Host, http.MethodPut, st.ControlURL+"/control/profile", payload, nil)
	return err
}

func (LoadProfile) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st loadProfileState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ControlURL == "" {
		return fault.Evidence{}, errors.New("load_profile: missing captured state")
	}
	var cur struct {
		Active struct {
			Shape   string  `json:"shape"`
			BaseRPS float64 `json:"base_rps"`
		} `json:"active"`
	}
	if _, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodGet, st.ControlURL+"/control/profile", nil, &cur); err != nil {
		return fault.Evidence{}, err
	}
	wantShape, _ := fault.ParamString(h.Params, "shape", "")
	if cur.Active.Shape != wantShape {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"shape":    cur.Active.Shape,
			"base_rps": cur.Active.BaseRPS,
		},
	}, nil
}

func (LoadProfile) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st loadProfileState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ControlURL == "" {
		return nil
	}
	if len(st.OrigProfile) > 0 {
		restore := make(map[string]any, len(st.OrigProfile))
		for k, v := range st.OrigProfile {
			if k == "ttl" {
				continue
			}
			restore[k] = v
		}
		_, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodPut, st.ControlURL+"/control/profile", restore, nil)
		return err
	}
	_, err = doHTTPJSON(ctx, env, h.Target.Host, http.MethodDelete, st.ControlURL+"/control/profile", nil, nil)
	return err
}

func (LoadProfile) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
