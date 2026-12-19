package faults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
)

// DiskPressure drives sandboxed fsync I/O or 8 MiB quota tmpfs saturation on edge-worker.
type DiskPressure struct{}

type diskPressureState struct {
	ChaosURL string `json:"chaos_url"`
	Phase    string `json:"phase"`
}

func (DiskPressure) Type() string  { return "disk_pressure" }
func (DiskPressure) Scope() string { return fault.ScopeAppHook }

func (DiskPressure) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("disk_pressure requires target.kind=container, got %q", target.Kind)
	}
	if strings.TrimSpace(target.Endpoints["chaos"]) == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", target.Name)
	}
	phase, _ := fault.ParamString(params, "phase", "io")
	if phase != "io" && phase != "fill" {
		return fmt.Errorf("disk_pressure phase must be io or fill, got %q", phase)
	}
	if phase == "io" {
		rate, _ := fault.ParamFloat(params, "write_mib_s", 64)
		if rate <= 0 || rate > 512 {
			return fmt.Errorf("write_mib_s must be in (0, 512], got %v", rate)
		}
	}
	return nil
}

func (DiskPressure) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	phase, _ := fault.ParamString(params, "phase", "io")
	base := strings.TrimRight(target.Endpoints["chaos"], "/")
	return []fault.PlannedAction{
		{
			Driver:      "http",
			Host:        target.Host,
			Description: fmt.Sprintf("start disk_pressure phase=%s on %s", phase, target.Name),
			Method:      http.MethodPost,
			URL:         base + "/chaos/disk",
		},
	}, nil
}

func (DiskPressure) Capture(_ context.Context, _ fault.Env, h *fault.Handle) error {
	base := strings.TrimRight(h.Target.Endpoints["chaos"], "/")
	if base == "" {
		return fmt.Errorf("target %q missing endpoints.chaos", h.Target.Name)
	}
	phase, _ := fault.ParamString(h.Params, "phase", "io")
	raw, err := encodeState(diskPressureState{
		ChaosURL: base,
		Phase:    phase,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (DiskPressure) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st diskPressureState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return errors.New("disk_pressure: missing captured state")
	}
	rate, _ := fault.ParamFloat(h.Params, "write_mib_s", 64)
	fsync, _ := fault.ParamBool(h.Params, "fsync", true)
	ttl := fault.RemainingTTL(env, h)

	_, err = doHTTPJSON(ctx, env, h.Target.Host, http.MethodPost, st.ChaosURL+"/chaos/disk", map[string]any{
		"phase":       st.Phase,
		"write_mib_s": rate,
		"fsync":       fsync,
		"ttl":         ttl,
	}, nil)
	return err
}

func (DiskPressure) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st diskPressureState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return fault.Evidence{}, errors.New("disk_pressure: missing captured state")
	}
	var resp struct {
		Disk struct {
			Active       bool    `json:"active"`
			Phase        string  `json:"phase"`
			Writes       int64   `json:"writes"`
			BytesWritten int64   `json:"bytes_written"`
			FsyncP99MS   float64 `json:"fsync_p99_ms"`
			ENOSPCErrors int64   `json:"enospc_errors"`
		} `json:"disk"`
	}
	if _, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodGet, st.ChaosURL+"/chaos/state", nil, &resp); err != nil {
		return fault.Evidence{}, err
	}
	if !resp.Disk.Active {
		return fault.Evidence{}, fault.ErrNotYet
	}
	if st.Phase == "fill" {
		if resp.Disk.ENOSPCErrors == 0 && resp.Disk.BytesWritten < 6*1024*1024 {
			return fault.Evidence{}, fault.ErrNotYet
		}
	} else if resp.Disk.Writes == 0 {
		return fault.Evidence{}, fault.ErrNotYet
	}

	ev := fault.Evidence{
		Metrics: map[string]any{
			"phase":         resp.Disk.Phase,
			"writes":        resp.Disk.Writes,
			"bytes_written": resp.Disk.BytesWritten,
			"fsync_p99_ms":  resp.Disk.FsyncP99MS,
			"enospc_errors": resp.Disk.ENOSPCErrors,
		},
	}
	if st.Phase == "fill" {
		ev.SideEffects = []recorder.SideEffect{{
			Kind:      "cgroup_memory_footprint",
			ApproxMiB: 8,
			Reason:    "tmpfs quota mount pages charged to edge-worker memory cgroup",
		}}
	}
	return ev, nil
}

func (DiskPressure) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st diskPressureState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ChaosURL == "" {
		return nil
	}
	status, err := doHTTPJSON(ctx, env, h.Target.Host, http.MethodDelete, st.ChaosURL+"/chaos/disk", nil, nil)
	if status == http.StatusNotFound {
		return nil
	}
	return err
}

func (DiskPressure) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
