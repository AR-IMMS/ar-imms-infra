package faults

import (
	"context"
	"errors"
	"fmt"
	"strconv"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// HostCPUStress spawns `chaos-runner stress cpu` on a host with a bounded duty cycle and TTL.
type HostCPUStress struct{}

func (HostCPUStress) Type() string  { return "host_cpu_stress" }
func (HostCPUStress) Scope() string { return fault.ScopeInfra }

func (HostCPUStress) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindHost {
		return fmt.Errorf("host_cpu_stress requires target.kind=host, got %q", target.Kind)
	}
	duty, _ := fault.ParamFloat(params, "duty", 0.9)
	if duty <= 0 || duty > 1.0 {
		return fmt.Errorf("duty must be in (0, 1.0], got %v", duty)
	}
	return nil
}

func (HostCPUStress) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	threads, _ := fault.ParamString(params, "threads", "auto-2")
	duty, _ := fault.ParamFloat(params, "duty", 0.9)
	return []fault.PlannedAction{{
		Driver:      "exec_spawn",
		Host:        target.Host,
		Description: fmt.Sprintf("spawn host CPU stress on %s (threads=%s duty=%.2f)", target.Name, threads, duty),
		Argv:        []string{"chaos-runner", "stress", "cpu", "--threads", threads, "--duty", strconv.FormatFloat(duty, 'f', 2, 64)},
	}}, nil
}

func (HostCPUStress) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	threadSpec, _ := fault.ParamString(h.Params, "threads", "auto-2")
	ex := env.Exec(h.Target.Host)
	if ex == nil {
		return fmt.Errorf("no exec driver for host %q", h.Target.Host)
	}
	raw, err := encodeState(hostStressState{
		AgentPath: resolveAgentPath(env, h.Target.Host),
		Threads:   resolveHostThreads(ctx, ex, threadSpec),
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (HostCPUStress) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st hostStressState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.AgentPath == "" {
		return errors.New("host_cpu_stress: missing captured state")
	}
	duty, _ := fault.ParamFloat(h.Params, "duty", 0.9)
	ttl := fault.RemainingTTL(env, h)

	pid, err := env.Exec(h.Target.Host).Spawn(ctx, driver.Command{
		Argv: []string{
			st.AgentPath, "stress", "cpu",
			"--threads", strconv.Itoa(st.Threads),
			"--duty", strconv.FormatFloat(duty, 'f', 2, 64),
			"--ttl", ttl,
		},
	})
	if err != nil {
		return err
	}
	st.PID = pid
	if raw, err := encodeState(st); err == nil {
		h.State = raw
	}
	return nil
}

func (HostCPUStress) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st hostStressState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.PID == "" {
		return fault.Evidence{}, fault.ErrNotYet
	}
	if !isPIDAlive(ctx, env.Exec(h.Target.Host), st.PID) {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"agent_pid": st.PID,
			"threads":   st.Threads,
		},
	}, nil
}

func (HostCPUStress) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	return revertStressPID(ctx, env, h)
}

func (HostCPUStress) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
