package faults

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

func resolveContainerID(ctx context.Context, env fault.Env, target *inventory.TargetRef) (string, error) {
	if target.ContainerID != "" {
		return target.ContainerID, nil
	}
	if target.Resolve == nil {
		return "", fmt.Errorf("container %q has no resolve specification", target.Name)
	}
	dk := env.Docker(target.Host)
	if dk == nil {
		return "", fmt.Errorf("no docker driver for host %q", target.Host)
	}
	id, err := dk.Resolve(ctx, *target.Resolve)
	if err != nil {
		return "", err
	}
	target.ContainerID = id
	return id, nil
}

func doHTTPJSON(ctx context.Context, env fault.Env, host, method, url string, payload any, out any) (int, error) {
	httpDrv := env.HTTP()
	if httpDrv == nil {
		return 0, errors.New("http driver is not configured")
	}
	var bodyReader io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return 0, err
		}
		bodyReader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bodyReader)
	if err != nil {
		return 0, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpDrv.Do(ctx, host, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && out != nil && len(respBytes) > 0 {
		if err := json.Unmarshal(respBytes, out); err != nil {
			return resp.StatusCode, fmt.Errorf("decode response from %s: %w", url, err)
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, fmt.Errorf("http %s %s returned status %d: %s",
			method, url, resp.StatusCode, strings.TrimSpace(string(respBytes)))
	}
	return resp.StatusCode, nil
}

func encodeState(v any) (json.RawMessage, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(raw), nil
}

func decodeState(raw json.RawMessage, dst any) (bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, err
	}
	return true, nil
}

func parseCPUStatThrottled(raw string) (int64, bool) {
	for _, line := range strings.Split(raw, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "nr_throttled" {
			n, err := strconv.ParseInt(fields[1], 10, 64)
			if err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

func readContainerThrottled(ctx context.Context, dk driver.Docker, cid string) (int64, error) {
	for _, path := range []string{"/sys/fs/cgroup/cpu.stat", "/sys/fs/cgroup/cpu/cpu.stat"} {
		res, err := dk.ExecIn(ctx, cid, "cat", path)
		if err == nil {
			if n, ok := parseCPUStatThrottled(res.Stdout); ok {
				return n, nil
			}
		}
	}
	return 0, fmt.Errorf("unable to read nr_throttled from cgroup cpu.stat for %s", cid)
}

func parseByteSize(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty byte size")
	}
	lower := strings.ToLower(s)
	multipliers := []struct {
		suffix string
		mult   int64
	}{
		{"gi", 1024 * 1024 * 1024},
		{"gb", 1000 * 1000 * 1000},
		{"g", 1024 * 1024 * 1024},
		{"mi", 1024 * 1024},
		{"mb", 1000 * 1000},
		{"m", 1024 * 1024},
		{"ki", 1024},
		{"kb", 1000},
		{"k", 1024},
		{"b", 1},
	}
	for _, m := range multipliers {
		if strings.HasSuffix(lower, m.suffix) {
			numStr := strings.TrimSpace(lower[:len(lower)-len(m.suffix)])
			n, err := strconv.ParseInt(numStr, 10, 64)
			if err != nil || n <= 0 {
				return 0, fmt.Errorf("invalid byte size %q", raw)
			}
			return n * m.mult, nil
		}
	}
	n, err := strconv.ParseInt(lower, 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("invalid byte size %q", raw)
	}
	return n, nil
}

func resolveAgentPath(env fault.Env, hostName string) string {
	if env != nil && env.Inventory() != nil {
		if h, ok := env.Inventory().HostByName(hostName); ok {
			if strings.TrimSpace(h.Agent.Path) != "" {
				return h.Agent.Path
			}
			if h.Connection.Driver == inventory.DriverLocal {
				if exe, err := os.Executable(); err == nil && exe != "" {
					return exe
				}
			}
		}
	}
	return "chaos-runner"
}

func resolveHostThreads(ctx context.Context, exec driver.Exec, spec string) int {
	spec = strings.TrimSpace(strings.ToLower(spec))
	if n, err := strconv.Atoi(spec); err == nil && n > 0 {
		return n
	}

	cpus := hostCPUCount(ctx, exec)
	if strings.HasPrefix(spec, "auto-") {
		if sub, err := strconv.Atoi(strings.TrimPrefix(spec, "auto-")); err == nil && sub >= 0 {
			n := cpus - sub
			if n < 1 {
				n = 1
			}
			return n
		}
	}
	return cpus
}

func hostCPUCount(ctx context.Context, exec driver.Exec) int {
	if exec != nil && strings.EqualFold(exec.OS(), "linux") {
		if res, err := exec.Run(ctx, driver.Command{Argv: []string{"nproc"}}); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(res.Stdout)); err == nil && n > 0 {
				return n
			}
		}
	}
	n := runtime.NumCPU()
	if n < 1 {
		return 1
	}
	return n
}

func ptr[T any](v T) *T { return &v }
