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

const defaultCPUPeriodUS = int64(100000)

// ContainerCPUThrottle limits container CPU quota via `docker update --cpu-quota/--cpu-period`.
type ContainerCPUThrottle struct{}

type cpuThrottleState struct {
	ContainerID   string               `json:"container_id"`
	OrigHostCfg   driver.HostResources `json:"orig_host_config"`
	BaseThrottled int64                `json:"base_throttled"`
	AppliedCPUs   float64              `json:"applied_cpus"`
}

func (ContainerCPUThrottle) Type() string  { return "container_cpu_throttle" }
func (ContainerCPUThrottle) Scope() string { return fault.ScopeInfra }

func (ContainerCPUThrottle) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("container_cpu_throttle requires target.kind=container, got %q", target.Kind)
	}
	cpus, ok := fault.ParamFloat(params, "cpus", 0)
	if !ok || cpus <= 0 || cpus > 64 {
		return fmt.Errorf("cpus must be in (0, 64], got %v", params["cpus"])
	}
	return nil
}

func (ContainerCPUThrottle) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	cpus, _ := fault.ParamFloat(params, "cpus", 0.15)
	quota := cpuQuotaFromCores(cpus, defaultCPUPeriodUS)
	return []fault.PlannedAction{
		{
			Driver:      "docker",
			Host:        target.Host,
			Description: fmt.Sprintf("throttle %s CPU to %.2f cores (quota=%d period=%d)", target.Name, cpus, quota, defaultCPUPeriodUS),
			Argv:        []string{"docker", "update", "--cpu-quota", strconv.FormatInt(quota, 10), "--cpu-period", strconv.FormatInt(defaultCPUPeriodUS, 10), target.Name},
		},
	}, nil
}

func (ContainerCPUThrottle) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	cid, err := resolveContainerID(ctx, env, &h.Target)
	if err != nil {
		return err
	}
	dk := env.Docker(h.Target.Host)
	info, err := dk.Inspect(ctx, cid)
	if err != nil {
		return err
	}
	baseThrottled, _ := readContainerThrottled(ctx, dk, cid)
	cpus, _ := fault.ParamFloat(h.Params, "cpus", 0.15)
	raw, err := encodeState(cpuThrottleState{
		ContainerID:   cid,
		OrigHostCfg:   info.HostConfig,
		BaseThrottled: baseThrottled,
		AppliedCPUs:   cpus,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (ContainerCPUThrottle) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st cpuThrottleState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return errors.New("container_cpu_throttle: missing captured state")
	}
	cpus := st.AppliedCPUs
	if cpus <= 0 {
		cpus, _ = fault.ParamFloat(h.Params, "cpus", 0.15)
	}
	period := defaultCPUPeriodUS
	quota := cpuQuotaFromCores(cpus, period)
	return env.Docker(h.Target.Host).Update(ctx, st.ContainerID, driver.UpdateResources{
		CPUQuota:  &quota,
		CPUPeriod: &period,
	})
}

func (ContainerCPUThrottle) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st cpuThrottleState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return fault.Evidence{}, errors.New("container_cpu_throttle: missing captured state")
	}
	cur, err := readContainerThrottled(ctx, env.Docker(h.Target.Host), st.ContainerID)
	if err != nil {
		return fault.Evidence{}, fault.ErrNotYet
	}
	delta := cur - st.BaseThrottled
	if delta <= 0 {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"nr_throttled_delta": delta,
			"nr_throttled_total": cur,
		},
	}, nil
}

func (ContainerCPUThrottle) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st cpuThrottleState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return nil
	}
	dk := env.Docker(h.Target.Host)
	if dk == nil {
		return nil
	}
	return dk.Update(ctx, st.ContainerID, restoreCPUResources(st.OrigHostCfg))
}

func (ContainerCPUThrottle) TTL(h *fault.Handle) fault.TTLSpec {
	var st cpuThrottleState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return fault.TTLSpec{}
	}
	argv := []string{"docker", "update"}
	if st.OrigHostCfg.NanoCPUs > 0 {
		argv = append(argv, "--cpus", strconv.FormatFloat(float64(st.OrigHostCfg.NanoCPUs)/1e9, 'f', -1, 64))
	} else if st.OrigHostCfg.CPUQuota > 0 {
		argv = append(argv, "--cpu-quota", strconv.FormatInt(st.OrigHostCfg.CPUQuota, 10))
		if st.OrigHostCfg.CPUPeriod > 0 {
			argv = append(argv, "--cpu-period", strconv.FormatInt(st.OrigHostCfg.CPUPeriod, 10))
		}
	} else {
		argv = append(argv, "--cpu-quota", "-1")
	}
	if st.OrigHostCfg.CpusetCPUs != "" {
		argv = append(argv, "--cpuset-cpus", st.OrigHostCfg.CpusetCPUs)
	}
	argv = append(argv, st.ContainerID)
	return fault.TTLSpec{
		Native: false,
		Reaper: []fault.ReaperAction{{Argv: argv}},
	}
}

func restoreCPUResources(orig driver.HostResources) driver.UpdateResources {
	var res driver.UpdateResources
	if orig.NanoCPUs > 0 {
		res.CPUs = ptr(float64(orig.NanoCPUs) / 1e9)
	} else if orig.CPUQuota > 0 {
		res.CPUQuota = ptr(orig.CPUQuota)
		if orig.CPUPeriod > 0 {
			res.CPUPeriod = ptr(orig.CPUPeriod)
		}
	} else {
		res.CPUQuota = ptr(int64(-1))
	}
	if orig.CpusetCPUs != "" {
		res.CpusetCPUs = ptr(orig.CpusetCPUs)
	}
	return res
}

func cpuQuotaFromCores(cpus float64, period int64) int64 {
	q := int64(cpus * float64(period))
	if q < 1000 {
		return 1000
	}
	return q
}
