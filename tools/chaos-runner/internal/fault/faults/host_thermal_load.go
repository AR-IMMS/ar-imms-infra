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

const defaultThermalPromQL = `max({__name__=~"(lhm_.*temperature.*|node_hwmon_temp_celsius|node_thermal_zone_temp)"})`

// HostThermalLoad spawns `chaos-runner stress thermal` across physical host cores.
type HostThermalLoad struct{}

func (HostThermalLoad) Type() string  { return "host_thermal_load" }
func (HostThermalLoad) Scope() string { return fault.ScopeInfra }

func (HostThermalLoad) Validate(_ map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindHost {
		return fmt.Errorf("host_thermal_load requires target.kind=host, got %q", target.Kind)
	}
	return nil
}

func (HostThermalLoad) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	threads, _ := fault.ParamString(params, "threads", "all")
	return []fault.PlannedAction{{
		Driver:      "exec_spawn",
		Host:        target.Host,
		Description: fmt.Sprintf("spawn sustained thermal load on %s (threads=%s)", target.Name, threads),
		Argv:        []string{"chaos-runner", "stress", "thermal", "--threads", threads},
	}}, nil
}

func (HostThermalLoad) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	threadSpec, _ := fault.ParamString(h.Params, "threads", "all")
	ex := env.Exec(h.Target.Host)
	if ex == nil {
		return fmt.Errorf("no exec driver for host %q", h.Target.Host)
	}
	st := hostStressState{
		AgentPath: resolveAgentPath(env, h.Target.Host),
		Threads:   resolveHostThreads(ctx, ex, threadSpec),
	}
	if env.PrometheusURL() != "" {
		q, _ := fault.ParamString(h.Params, "prometheus_query", defaultThermalPromQL)
		if val, ok, err := queryPrometheusMax(ctx, env, env.PrometheusURL(), q); err == nil && ok {
			st.BaseTempC = val
			st.HasTemp = true
		}
	}
	raw, err := encodeState(st)
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (HostThermalLoad) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st hostStressState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.AgentPath == "" {
		return errors.New("host_thermal_load: missing captured state")
	}
	ttl := fault.RemainingTTL(env, h)
	pid, err := env.Exec(h.Target.Host).Spawn(ctx, driver.Command{
		Argv: []string{
			st.AgentPath, "stress", "thermal",
			"--threads", strconv.Itoa(st.Threads),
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

func (HostThermalLoad) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st hostStressState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.PID == "" {
		return fault.Evidence{}, fault.ErrNotYet
	}
	if !isPIDAlive(ctx, env.Exec(h.Target.Host), st.PID) {
		return fault.Evidence{}, fault.ErrNotYet
	}

	metrics := map[string]any{
		"agent_pid": st.PID,
		"threads":   st.Threads,
	}
	if env.PrometheusURL() != "" && st.HasTemp {
		q, _ := fault.ParamString(h.Params, "prometheus_query", defaultThermalPromQL)
		minDelta, _ := fault.ParamFloat(h.Params, "min_delta_c", 2.0)
		curTemp, hasVal, err := queryPrometheusMax(ctx, env, env.PrometheusURL(), q)
		if err != nil || !hasVal {
			return fault.Evidence{}, fault.ErrNotYet
		}
		delta := curTemp - st.BaseTempC
		metrics["base_temp_c"] = st.BaseTempC
		metrics["current_temp_c"] = curTemp
		metrics["temp_delta_c"] = delta
		if delta < minDelta {
			return fault.Evidence{}, fault.ErrNotYet
		}
	}
	return fault.Evidence{Metrics: metrics}, nil
}

func (HostThermalLoad) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	return revertStressPID(ctx, env, h)
}

func (HostThermalLoad) TTL(_ *fault.Handle) fault.TTLSpec {
	return fault.TTLSpec{Native: true}
}
