package reaper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
)

// Lease persists target-side dead-man revert actions until Deadline.
type Lease struct {
	HandleID string               `json:"handle_id"`
	Host     string               `json:"host"`
	Deadline time.Time            `json:"deadline"`
	Actions  []fault.ReaperAction `json:"actions"`
	PID      string               `json:"pid,omitempty"`
}

// LeasesDir returns the directory holding active reaper lease files.
func LeasesDir(stateDir string) string {
	if stateDir == "" {
		stateDir = ".chaos/state"
	}
	return filepath.Join(stateDir, "leases")
}

// LeasePath returns the canonical path for handleID's lease file.
func LeasePath(stateDir, handleID string) string {
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(handleID)
	return filepath.Join(LeasesDir(stateDir), safe+".json")
}

// Arm writes the lease file on the target host and spawns a detached reaper process.
func Arm(ctx context.Context, exec driver.Exec, agentBin, stateDir string, lease Lease, isLocal bool) (string, error) {
	if len(lease.Actions) == 0 {
		return "", nil
	}
	if agentBin == "" {
		if exe, err := os.Executable(); err == nil {
			agentBin = exe
		} else {
			agentBin = "chaos-runner"
		}
	}

	raw, err := json.MarshalIndent(lease, "", "  ")
	if err != nil {
		return "", err
	}

	var lp string
	if isLocal {
		lp = LeasePath(stateDir, lease.HandleID)
		if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
			return "", fmt.Errorf("create leases dir: %w", err)
		}
		if err := os.WriteFile(lp, raw, 0o644); err != nil {
			return "", fmt.Errorf("write lease %s: %w", lp, err)
		}
	} else {
		// Remote hosts keep leases under /tmp/arimms-chaos-leases to avoid assuming local state_dir paths.
		safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(lease.HandleID)
		lp = "/tmp/arimms-chaos-leases/" + safe + ".json"
		cmd := fmt.Sprintf("mkdir -p /tmp/arimms-chaos-leases && cat > %s", shellQuote(lp))
		if _, err := exec.Run(ctx, driver.Command{Argv: []string{"sh", "-c", cmd}, Stdin: string(raw)}); err != nil {
			return "", fmt.Errorf("write remote lease %s: %w", lp, err)
		}
	}

	pid, err := exec.Spawn(ctx, driver.Command{
		Argv: []string{agentBin, "reaper", "--lease", lp},
	})
	if err != nil {
		return lp, fmt.Errorf("spawn reaper: %w", err)
	}
	return pid, nil
}

// Disarm removes handleID's lease file so a running reaper exits without reverting.
func Disarm(ctx context.Context, exec driver.Exec, stateDir, handleID string, isLocal bool) error {
	if isLocal {
		err := os.Remove(LeasePath(stateDir, handleID))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	safe := strings.NewReplacer("/", "_", "\\", "_", ":", "_").Replace(handleID)
	lp := "/tmp/arimms-chaos-leases/" + safe + ".json"
	_, err := exec.Run(ctx, driver.Command{Argv: []string{"rm", "-f", lp}})
	return err
}

// ListLeases returns all currently armed local lease files.
func ListLeases(stateDir string) ([]Lease, error) {
	dir := LeasesDir(stateDir)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Lease
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}
		var l Lease
		if err := json.Unmarshal(raw, &l); err == nil {
			out = append(out, l)
		}
	}
	return out, nil
}

// RunLease blocks until Deadline (or lease removal) and then executes the revert actions.
func RunLease(ctx context.Context, leasePath string, clk clock.Clock, exec driver.Exec, httpClient driver.HTTP) error {
	raw, err := os.ReadFile(leasePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read lease %s: %w", leasePath, err)
	}
	var lease Lease
	if err := json.Unmarshal(raw, &lease); err != nil {
		return fmt.Errorf("parse lease %s: %w", leasePath, err)
	}

	if clk == nil {
		clk = clock.Real{}
	}
	tk := clk.NewTicker(time.Second)
	defer tk.Stop()

	for clk.Now().Before(lease.Deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tk.C():
			if _, err := os.Stat(leasePath); errors.Is(err, os.ErrNotExist) {
				// Disarmed normally by controller.
				return nil
			}
		}
	}

	// Double-check lease wasn't disarmed right as the deadline hit.
	if _, err := os.Stat(leasePath); errors.Is(err, os.ErrNotExist) {
		return nil
	}

	var errs []error
	for _, act := range lease.Actions {
		if len(act.Argv) > 0 && exec != nil {
			if _, err := exec.Run(ctx, driver.Command{Argv: act.Argv}); err != nil {
				log.Printf("reaper action %v error: %v", act.Argv, err)
				errs = append(errs, err)
			}
		}
		if act.HTTP != nil && httpClient != nil {
			var bodyReader io.Reader
			if act.HTTP.Body != "" {
				bodyReader = strings.NewReader(act.HTTP.Body)
			}
			req, reqErr := http.NewRequestWithContext(ctx, act.HTTP.Method, act.HTTP.URL, bodyReader)
			if reqErr != nil {
				errs = append(errs, reqErr)
				continue
			}
			for k, v := range act.HTTP.Header {
				req.Header.Set(k, v)
			}
			resp, httpErr := httpClient.Do(ctx, "local", req)
			if httpErr != nil {
				log.Printf("reaper http %s %s error: %v", act.HTTP.Method, act.HTTP.URL, httpErr)
				errs = append(errs, httpErr)
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
		}
	}
	_ = os.Remove(leasePath)
	return errors.Join(errs...)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
