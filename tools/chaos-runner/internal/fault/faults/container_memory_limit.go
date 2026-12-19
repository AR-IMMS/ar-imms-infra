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

// ContainerMemoryLimit updates a container's cgroup memory/swap cap via `docker update`.
type ContainerMemoryLimit struct{}

type memoryLimitState struct {
	ContainerID string               `json:"container_id"`
	OrigHostCfg driver.HostResources `json:"orig_host_config"`
	TargetBytes int64                `json:"target_bytes"`
}

func (ContainerMemoryLimit) Type() string  { return "container_memory_limit" }
func (ContainerMemoryLimit) Scope() string { return fault.ScopeInfra }

func (ContainerMemoryLimit) Validate(params map[string]any, target inventory.TargetRef) error {
	if target.Kind != inventory.KindContainer {
		return fmt.Errorf("container_memory_limit requires target.kind=container, got %q", target.Kind)
	}
	raw, _ := fault.ParamString(params, "memory", "")
	bytes, err := parseByteSize(raw)
	if err != nil || bytes < 16*1024*1024 {
		return fmt.Errorf("memory must be a valid size >= 16Mi, got %q", raw)
	}
	return nil
}

func (ContainerMemoryLimit) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	raw, _ := fault.ParamString(params, "memory", "64Mi")
	bytes, err := parseByteSize(raw)
	if err != nil {
		return nil, err
	}
	bStr := strconv.FormatInt(bytes, 10)
	return []fault.PlannedAction{
		{
			Driver:      "docker",
			Host:        target.Host,
			Description: fmt.Sprintf("cap %s memory & swap to %s", target.Name, raw),
			Argv:        []string{"docker", "update", "--memory", bStr, "--memory-swap", bStr, target.Name},
		},
	}, nil
}

func (ContainerMemoryLimit) Capture(ctx context.Context, env fault.Env, h *fault.Handle) error {
	cid, err := resolveContainerID(ctx, env, &h.Target)
	if err != nil {
		return err
	}
	info, err := env.Docker(h.Target.Host).Inspect(ctx, cid)
	if err != nil {
		return err
	}
	rawMem, _ := fault.ParamString(h.Params, "memory", "64Mi")
	bytes, err := parseByteSize(rawMem)
	if err != nil {
		return err
	}
	raw, err := encodeState(memoryLimitState{
		ContainerID: cid,
		OrigHostCfg: info.HostConfig,
		TargetBytes: bytes,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (ContainerMemoryLimit) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st memoryLimitState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return errors.New("container_memory_limit: missing captured state")
	}
	mem := st.TargetBytes
	return env.Docker(h.Target.Host).Update(ctx, st.ContainerID, driver.UpdateResources{
		MemoryBytes:     &mem,
		MemorySwapBytes: &mem,
	})
}

func (ContainerMemoryLimit) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st memoryLimitState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return fault.Evidence{}, errors.New("container_memory_limit: missing captured state")
	}
	info, err := env.Docker(h.Target.Host).Inspect(ctx, st.ContainerID)
	if err != nil {
		return fault.Evidence{}, err
	}
	if info.HostConfig.Memory != st.TargetBytes {
		return fault.Evidence{}, fault.ErrNotYet
	}
	return fault.Evidence{
		Metrics: map[string]any{"memory_limit_bytes": info.HostConfig.Memory},
	}, nil
}

func (ContainerMemoryLimit) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st memoryLimitState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return nil
	}
	dk := env.Docker(h.Target.Host)
	if dk == nil {
		return nil
	}
	return dk.Update(ctx, st.ContainerID, restoreMemoryResources(st.OrigHostCfg))
}

func (ContainerMemoryLimit) TTL(h *fault.Handle) fault.TTLSpec {
	var st memoryLimitState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || st.ContainerID == "" {
		return fault.TTLSpec{}
	}
	res := restoreMemoryResources(st.OrigHostCfg)
	argv := []string{"docker", "update"}
	if res.MemoryBytes != nil {
		argv = append(argv, "--memory", strconv.FormatInt(*res.MemoryBytes, 10))
	}
	if res.MemorySwapBytes != nil {
		argv = append(argv, "--memory-swap", strconv.FormatInt(*res.MemorySwapBytes, 10))
	}
	if res.MemoryReservation != nil {
		argv = append(argv, "--memory-reservation", strconv.FormatInt(*res.MemoryReservation, 10))
	}
	argv = append(argv, st.ContainerID)
	return fault.TTLSpec{
		Native: false,
		Reaper: []fault.ReaperAction{{Argv: argv}},
	}
}

func restoreMemoryResources(orig driver.HostResources) driver.UpdateResources {
	res := driver.UpdateResources{
		MemoryBytes: ptr(orig.Memory),
	}
	if orig.Memory > 0 || orig.MemorySwap != 0 {
		res.MemorySwapBytes = ptr(orig.MemorySwap)
	}
	if orig.MemoryReservation > 0 {
		res.MemoryReservation = ptr(orig.MemoryReservation)
	}
	return res
}
