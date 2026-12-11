package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// HostResources holds the container resource configuration captured before fault injection.
type HostResources struct {
	NanoCPUs          int64  `json:"NanoCpus"`
	CPUQuota          int64  `json:"CpuQuota"`
	CPUPeriod         int64  `json:"CpuPeriod"`
	CpusetCPUs        string `json:"CpusetCpus"`
	Memory            int64  `json:"Memory"`
	MemorySwap        int64  `json:"MemorySwap"`
	MemoryReservation int64  `json:"MemoryReservation"`
}

// ContainerInfo represents the inspected state of a Docker container.
type ContainerInfo struct {
	ID           string        `json:"id"`
	Name         string        `json:"name"`
	Running      bool          `json:"running"`
	HealthStatus string        `json:"health_status"`
	RestartCount int           `json:"restart_count"`
	ExitCode     int           `json:"exit_code"`
	HostConfig   HostResources `json:"host_config"`
}

// UpdateResources specifies resource fields to mutate via `docker update`.
type UpdateResources struct {
	CPUs              *float64 `json:"cpus,omitempty"`
	CPUQuota          *int64   `json:"cpu_quota,omitempty"`
	CPUPeriod         *int64   `json:"cpu_period,omitempty"`
	CpusetCPUs        *string  `json:"cpuset_cpus,omitempty"`
	MemoryBytes       *int64   `json:"memory_bytes,omitempty"`
	MemorySwapBytes   *int64   `json:"memory_swap_bytes,omitempty"`
	MemoryReservation *int64   `json:"memory_reservation,omitempty"`
}

// Event represents a Docker engine event returned by `docker events`.
type Event struct {
	Type     string    `json:"Type"`
	Action   string    `json:"Action"`
	ExitCode string    `json:"exit_code,omitempty"`
	Time     time.Time `json:"time"`
}

// Docker abstracts Docker Engine operations on a host.
type Docker interface {
	Resolve(ctx context.Context, spec inventory.ResolveSpec) (string, error)
	Inspect(ctx context.Context, id string) (ContainerInfo, error)
	Update(ctx context.Context, id string, res UpdateResources) error
	Events(ctx context.Context, id string, since, until time.Time, kinds ...string) ([]Event, error)
	ExecIn(ctx context.Context, id string, argv ...string) (Result, error)
}

// CLIDocker implements Docker by invoking the `docker` CLI over an Exec driver.
type CLIDocker struct {
	exec Exec
}

// NewCLIDocker wraps an Exec driver with Docker CLI operations.
func NewCLIDocker(exec Exec) *CLIDocker {
	return &CLIDocker{exec: exec}
}

// Resolve finds the container ID matching spec via `docker ps`.
func (d *CLIDocker) Resolve(ctx context.Context, spec inventory.ResolveSpec) (string, error) {
	if spec.ContainerName != "" {
		res, err := d.exec.Run(ctx, Command{
			Argv: []string{"docker", "ps", "-q", "--no-trunc", "--filter", "name=^/" + spec.ContainerName + "$"},
		})
		if err != nil {
			return "", err
		}
		lines := nonEmptyLines(res.Stdout)
		if len(lines) == 0 {
			return "", fmt.Errorf("docker container %q not running", spec.ContainerName)
		}
		return lines[0], nil
	}

	if spec.ComposeProject == "" || spec.ComposeService == "" {
		return "", errors.New("resolve spec requires compose_project+compose_service or container_name")
	}
	res, err := d.exec.Run(ctx, Command{
		Argv: []string{
			"docker", "ps", "-q", "--no-trunc",
			"--filter", "label=com.docker.compose.project=" + spec.ComposeProject,
			"--filter", "label=com.docker.compose.service=" + spec.ComposeService,
		},
	})
	if err != nil {
		return "", err
	}
	lines := nonEmptyLines(res.Stdout)
	if len(lines) == 0 {
		return "", fmt.Errorf("no running container for compose %s/%s", spec.ComposeProject, spec.ComposeService)
	}
	return lines[0], nil
}

type rawDockerInspect struct {
	ID           string `json:"Id"`
	Name         string `json:"Name"`
	RestartCount int    `json:"RestartCount"`
	State        struct {
		Running  bool `json:"Running"`
		ExitCode int  `json:"ExitCode"`
		Health   *struct {
			Status string `json:"Status"`
		} `json:"Health"`
	} `json:"State"`
	HostConfig HostResources `json:"HostConfig"`
}

// Inspect returns container health, restart count, and HostConfig resource baselines.
func (d *CLIDocker) Inspect(ctx context.Context, id string) (ContainerInfo, error) {
	res, err := d.exec.Run(ctx, Command{Argv: []string{"docker", "inspect", id}})
	if err != nil {
		return ContainerInfo{}, err
	}
	var parsed []rawDockerInspect
	if err := json.Unmarshal([]byte(res.Stdout), &parsed); err != nil {
		return ContainerInfo{}, fmt.Errorf("parse docker inspect output: %w", err)
	}
	if len(parsed) == 0 {
		return ContainerInfo{}, fmt.Errorf("docker inspect %s returned empty list", id)
	}
	item := parsed[0]
	health := "none"
	if item.State.Health != nil && item.State.Health.Status != "" {
		health = item.State.Health.Status
	}
	return ContainerInfo{
		ID:           item.ID,
		Name:         strings.TrimPrefix(item.Name, "/"),
		Running:      item.State.Running,
		HealthStatus: health,
		RestartCount: item.RestartCount,
		ExitCode:     item.State.ExitCode,
		HostConfig:   item.HostConfig,
	}, nil
}

// Update applies resource limits via `docker update`.
func (d *CLIDocker) Update(ctx context.Context, id string, r UpdateResources) error {
	argv := []string{"docker", "update"}
	if r.CPUs != nil {
		argv = append(argv, "--cpus", strconv.FormatFloat(*r.CPUs, 'f', -1, 64))
	}
	if r.CPUQuota != nil {
		argv = append(argv, "--cpu-quota", strconv.FormatInt(*r.CPUQuota, 10))
	}
	if r.CPUPeriod != nil {
		argv = append(argv, "--cpu-period", strconv.FormatInt(*r.CPUPeriod, 10))
	}
	if r.CpusetCPUs != nil && *r.CpusetCPUs != "" {
		argv = append(argv, "--cpuset-cpus", *r.CpusetCPUs)
	}
	if r.MemoryBytes != nil {
		argv = append(argv, "--memory", strconv.FormatInt(*r.MemoryBytes, 10))
	}
	if r.MemorySwapBytes != nil {
		argv = append(argv, "--memory-swap", strconv.FormatInt(*r.MemorySwapBytes, 10))
	}
	if r.MemoryReservation != nil {
		argv = append(argv, "--memory-reservation", strconv.FormatInt(*r.MemoryReservation, 10))
	}
	if len(argv) == 2 {
		return nil
	}
	argv = append(argv, id)
	_, err := d.exec.Run(ctx, Command{Argv: argv})
	return err
}

type rawDockerEvent struct {
	Type     string `json:"Type"`
	Action   string `json:"Action"`
	TimeNano int64  `json:"timeNano"`
	Time     int64  `json:"time"`
	Actor    struct {
		Attributes map[string]string `json:"Attributes"`
	} `json:"Actor"`
}

// Events fetches container events between since and until.
func (d *CLIDocker) Events(ctx context.Context, id string, since, until time.Time, kinds ...string) ([]Event, error) {
	argv := []string{
		"docker", "events",
		"--since", since.UTC().Format(time.RFC3339Nano),
		"--until", until.UTC().Format(time.RFC3339Nano),
		"--filter", "container=" + id,
		"--format", "{{json .}}",
	}
	for _, k := range kinds {
		argv = append(argv, "--filter", "event="+k)
	}
	res, err := d.exec.Run(ctx, Command{Argv: argv})
	if err != nil {
		return nil, err
	}
	var out []Event
	for _, line := range nonEmptyLines(res.Stdout) {
		var raw rawDockerEvent
		if err := json.Unmarshal([]byte(line), &raw); err != nil {
			continue
		}
		ts := time.Unix(raw.Time, 0).UTC()
		if raw.TimeNano > 0 {
			ts = time.Unix(0, raw.TimeNano).UTC()
		}
		out = append(out, Event{
			Type:     raw.Type,
			Action:   raw.Action,
			ExitCode: raw.Actor.Attributes["exitCode"],
			Time:     ts,
		})
	}
	return out, nil
}

// ExecIn runs argv inside container id using `docker exec`.
func (d *CLIDocker) ExecIn(ctx context.Context, id string, argv ...string) (Result, error) {
	if len(argv) == 0 {
		return Result{}, errors.New("empty docker exec argv")
	}
	cmdArgv := append([]string{"docker", "exec", id}, argv...)
	return d.exec.Run(ctx, Command{Argv: cmdArgv})
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
