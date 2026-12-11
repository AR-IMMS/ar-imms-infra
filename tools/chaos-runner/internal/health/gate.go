package health

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/reaper"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/scenario"
	"gopkg.in/yaml.v3"
)

// Profile defines steady-state gate timing and thresholds.
type Profile struct {
	Timeout               scenario.Duration `yaml:"timeout"`
	Interval              scenario.Duration `yaml:"interval"`
	Consecutive           int               `yaml:"consecutive"`
	PingSamples           int               `yaml:"ping_samples"`
	PingP95MaxMS          float64           `yaml:"ping_p95_max_ms"`
	PingMaxErrorRatio     float64           `yaml:"ping_max_error_ratio"`
	MaxTempAboveBaselineC float64           `yaml:"max_temp_above_baseline_c"`
}

// ProfilesFile maps named health gate profiles from YAML.
type ProfilesFile struct {
	Profiles map[string]Profile `yaml:"profiles"`
}

// DefaultProfile returns the standard steady-state health gate profile for mode.
func DefaultProfile(mode string) Profile {
	timeout := 3 * time.Minute
	if mode == scenario.ModeFastDemo {
		timeout = 90 * time.Second
	}
	return Profile{
		Timeout:               scenario.Duration{Duration: timeout},
		Interval:              scenario.Duration{Duration: 5 * time.Second},
		Consecutive:           3,
		PingSamples:           10,
		PingP95MaxMS:          300,
		PingMaxErrorRatio:     0.05,
		MaxTempAboveBaselineC: 3.0,
	}
}

// LoadProfiles loads health gate profiles from YAML, falling back to DefaultProfile if missing.
func LoadProfiles(path string) (map[string]Profile, error) {
	if strings.TrimSpace(path) == "" {
		return map[string]Profile{"default": DefaultProfile(scenario.ModeFull)}, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read health profiles %s: %w", path, err)
	}
	var pf ProfilesFile
	if err := yaml.Unmarshal(raw, &pf); err != nil {
		return nil, fmt.Errorf("parse health profiles %s: %w", path, err)
	}
	if pf.Profiles == nil {
		pf.Profiles = make(map[string]Profile)
	}
	return pf.Profiles, nil
}

// Config configures a single Gate.Check execution.
type Config struct {
	Profile       Profile
	StateDir      string
	CooldownCheck bool
	BaselineTempC float64
}

// Result reports the outcome of a steady-state gate check.
type Result struct {
	Passed        bool      `json:"passed"`
	At            time.Time `json:"at"`
	Reason        string    `json:"reason,omitempty"`
	BaselineTempC float64   `json:"baseline_temp_c,omitempty"`
}

// Gate verifies that containers, proxies, hooks, leases, and optional sensors are healthy.
type Gate struct{}

// NewGate constructs a steady-state Gate.
func NewGate() *Gate { return &Gate{} }

// Check evaluates all steady-state invariants until Consecutive passes occur or Timeout expires.
func (g *Gate) Check(ctx context.Context, env fault.Env, cfg Config) Result {
	clk := env.Clock()
	prof := cfg.Profile
	if prof.Consecutive <= 0 {
		prof.Consecutive = 3
	}
	if prof.Interval.Duration <= 0 {
		prof.Interval.Duration = 5 * time.Second
	}
	if prof.Timeout.Duration <= 0 {
		prof.Timeout.Duration = 90 * time.Second
	}
	if prof.PingSamples <= 0 {
		prof.PingSamples = 10
	}
	if prof.PingP95MaxMS <= 0 {
		prof.PingP95MaxMS = 300
	}
	if prof.PingMaxErrorRatio <= 0 {
		prof.PingMaxErrorRatio = 0.05
	}

	deadline := clk.Now().Add(prof.Timeout.Duration)
	streak := 0
	var lastReason string
	var prevRestarts map[string]int
	var lastTemp float64

	evaluate := func() (bool, string) {
		ok, reason, restarts, tempC := g.checkOnce(ctx, env, cfg, prof, prevRestarts)
		if ok {
			if prevRestarts == nil {
				prevRestarts = restarts
			}
			if tempC > 0 {
				lastTemp = tempC
			}
		} else {
			prevRestarts = nil
		}
		return ok, reason
	}

	if ok, reason := evaluate(); ok {
		streak++
		if streak >= prof.Consecutive {
			return Result{Passed: true, At: clk.Now(), BaselineTempC: lastTemp}
		}
	} else {
		lastReason = reason
		streak = 0
	}

	tk := clk.NewTicker(prof.Interval.Duration)
	defer tk.Stop()

	for clk.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return Result{Passed: false, At: clk.Now(), Reason: ctx.Err().Error()}
		case <-tk.C():
			if ok, reason := evaluate(); ok {
				streak++
				if streak >= prof.Consecutive {
					return Result{Passed: true, At: clk.Now(), BaselineTempC: lastTemp}
				}
			} else {
				lastReason = reason
				streak = 0
			}
		}
	}
	if lastReason == "" {
		lastReason = "health gate timed out"
	}
	return Result{Passed: false, At: clk.Now(), Reason: lastReason}
}

func (g *Gate) checkOnce(
	ctx context.Context,
	env fault.Env,
	cfg Config,
	prof Profile,
	prevRestarts map[string]int,
) (bool, string, map[string]int, float64) {
	inv := env.Inventory()
	restarts := make(map[string]int, len(inv.Containers))

	for _, c := range inv.Containers {
		dk := env.Docker(c.Host)
		if dk == nil {
			continue
		}
		cid, err := dk.Resolve(ctx, c.Resolve)
		if err != nil {
			return false, fmt.Sprintf("container %s not running: %v", c.Name, err), nil, 0
		}
		info, err := dk.Inspect(ctx, cid)
		if err != nil {
			return false, fmt.Sprintf("inspect %s: %v", c.Name, err), nil, 0
		}
		if !info.Running {
			return false, fmt.Sprintf("container %s is not running", c.Name), nil, 0
		}
		if info.HealthStatus != "" && info.HealthStatus != "none" && info.HealthStatus != "healthy" {
			return false, fmt.Sprintf("container %s health=%s", c.Name, info.HealthStatus), nil, 0
		}
		if prevRestarts != nil {
			if prev, ok := prevRestarts[c.Name]; ok && info.RestartCount != prev {
				return false, fmt.Sprintf("container %s RestartCount changed (%d -> %d)", c.Name, prev, info.RestartCount), nil, 0
			}
		}
		restarts[c.Name] = info.RestartCount

		if c.Labels.Values["role"] == "gateway" {
			if hz := c.Endpoints["health"]; hz != "" {
				if code, err := simpleGET(ctx, env, c.Host, hz); err != nil || code != http.StatusOK {
					return false, fmt.Sprintf("gateway %s /healthz status=%d err=%v", c.Name, code, err), nil, 0
				}
			}
			if pingURL := c.Endpoints["ping"]; pingURL != "" {
				stats, err := RunHTTPProbe(ctx, env, c.Host, pingURL, prof.PingSamples)
				if err != nil {
					return false, fmt.Sprintf("gateway %s ping probe: %v", c.Name, err), nil, 0
				}
				if stats.ErrorRatio > prof.PingMaxErrorRatio {
					return false, fmt.Sprintf("gateway %s ping error_ratio=%.2f > %.2f", c.Name, stats.ErrorRatio, prof.PingMaxErrorRatio), nil, 0
				}
				if stats.P95MS > prof.PingP95MaxMS {
					return false, fmt.Sprintf("gateway %s ping p95=%.1fms > %.1fms", c.Name, stats.P95MS, prof.PingP95MaxMS), nil, 0
				}
			}
		}

		if chaosURL := c.Endpoints["chaos"]; chaosURL != "" {
			if err := checkWorkerHooksIdle(ctx, env, c.Host, chaosURL); err != nil {
				return false, fmt.Sprintf("worker %s hooks active: %v", c.Name, err), nil, 0
			}
		}
	}

	for _, svc := range inv.Services {
		if svc.Labels.Values["role"] == "netproxy" {
			if apiURL := svc.Endpoints["api"]; apiURL != "" {
				if err := checkToxiproxyClean(ctx, env, svc.Host, apiURL); err != nil {
					return false, fmt.Sprintf("toxiproxy %s not clean: %v", svc.Name, err), nil, 0
				}
			}
		}
	}

	stateDir := cfg.StateDir
	if stateDir == "" {
		stateDir = inv.StateDir
	}
	if leases, err := reaper.ListLeases(stateDir); err == nil && len(leases) > 0 {
		return false, fmt.Sprintf("%d reaper lease(s) still present", len(leases)), nil, 0
	}

	var curTemp float64
	if env.PrometheusURL() != "" {
		const q = `max({__name__=~"(lhm_.*temperature.*|node_hwmon_temp_celsius|node_thermal_zone_temp)"})`
		if t, ok, err := queryPromScalar(ctx, env, env.PrometheusURL(), q); err == nil && ok {
			curTemp = t
			if cfg.CooldownCheck && cfg.BaselineTempC > 0 && curTemp > cfg.BaselineTempC+prof.MaxTempAboveBaselineC {
				return false, fmt.Sprintf("temperature %.1fC still above cooldown threshold %.1fC",
					curTemp, cfg.BaselineTempC+prof.MaxTempAboveBaselineC), nil, 0
			}
		}
	}
	return true, "", restarts, curTemp
}

// ProbeStats summarizes an HTTP probe batch.
type ProbeStats struct {
	Samples     int
	Errors      int
	ErrorRatio  float64
	P95MS       float64
	StatusCount map[int]int
}

// RunHTTPProbe sends samples GET requests to targetURL and summarizes status codes and p95 latency.
func RunHTTPProbe(ctx context.Context, env fault.Env, host, targetURL string, samples int) (ProbeStats, error) {
	if samples <= 0 {
		samples = 10
	}
	httpDrv := env.HTTP()
	if httpDrv == nil {
		return ProbeStats{}, fmt.Errorf("http driver not configured")
	}
	stats := ProbeStats{
		Samples:     samples,
		StatusCount: make(map[int]int),
	}
	latencies := make([]float64, 0, samples)
	for i := 0; i < samples; i++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return stats, err
		}
		start := time.Now()
		resp, err := httpDrv.Do(ctx, host, req)
		latencies = append(latencies, float64(time.Since(start).Microseconds())/1000.0)
		if err != nil {
			stats.Errors++
			continue
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		resp.Body.Close()
		stats.StatusCount[resp.StatusCode]++
		if resp.StatusCode >= 500 {
			stats.Errors++
		}
	}
	stats.ErrorRatio = float64(stats.Errors) / float64(samples)
	sort.Float64s(latencies)
	idx := int(float64(len(latencies))*0.95) - 1
	if idx < 0 {
		idx = 0
	}
	if idx >= len(latencies) {
		idx = len(latencies) - 1
	}
	stats.P95MS = latencies[idx]
	return stats, nil
}

func simpleGET(ctx context.Context, env fault.Env, host, targetURL string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return 0, err
	}
	resp, err := env.HTTP().Do(ctx, host, req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
	resp.Body.Close()
	return resp.StatusCode, nil
}

func checkWorkerHooksIdle(ctx context.Context, env fault.Env, host, baseURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/chaos/state", nil)
	if err != nil {
		return err
	}
	resp, err := env.HTTP().Do(ctx, host, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	var st struct {
		Latency    struct{ Active bool } `json:"latency"`
		MemoryLeak struct{ Active bool } `json:"memory_leak"`
		Disk       struct{ Active bool } `json:"disk"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return err
	}
	if st.Latency.Active || st.MemoryLeak.Active || st.Disk.Active {
		return fmt.Errorf("active hooks: latency=%v leak=%v disk=%v", st.Latency.Active, st.MemoryLeak.Active, st.Disk.Active)
	}
	return nil
}

func checkToxiproxyClean(ctx context.Context, env fault.Env, host, apiURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(apiURL, "/")+"/proxies", nil)
	if err != nil {
		return err
	}
	resp, err := env.HTTP().Do(ctx, host, req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("status %d", resp.StatusCode)
	}
	var proxies map[string]struct {
		Toxics []json.RawMessage `json:"toxics"`
	}
	if err := json.Unmarshal(raw, &proxies); err != nil {
		return err
	}
	for name, p := range proxies {
		if len(p.Toxics) > 0 {
			return fmt.Errorf("proxy %s still has %d toxics", name, len(p.Toxics))
		}
	}
	return nil
}

func queryPromScalar(ctx context.Context, env fault.Env, promURL, promQL string) (float64, bool, error) {
	u := strings.TrimRight(promURL, "/") + "/api/v1/query?query=" + promQL
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, false, err
	}
	resp, err := env.HTTP().Do(ctx, "local", req)
	if err != nil {
		return 0, false, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, false, fmt.Errorf("prometheus status %d", resp.StatusCode)
	}
	var parsed struct {
		Status string `json:"status"`
		Data   struct {
			Result []struct {
				Value [2]any `json:"value"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Status != "success" || len(parsed.Data.Result) == 0 {
		return 0, false, err
	}
	s, ok := parsed.Data.Result[0].Value[1].(string)
	if !ok {
		return 0, false, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false, err
	}
	return v, true, nil
}
