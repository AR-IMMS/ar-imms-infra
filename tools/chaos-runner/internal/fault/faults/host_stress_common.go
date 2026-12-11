package faults

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
)

type hostStressState struct {
	AgentPath string  `json:"agent_path"`
	Threads   int     `json:"threads"`
	PID       string  `json:"pid,omitempty"`
	BaseTempC float64 `json:"base_temp_c,omitempty"`
	HasTemp   bool    `json:"has_temp,omitempty"`
}

func isPIDAlive(ctx context.Context, exec driver.Exec, pid string) bool {
	if exec == nil || strings.TrimSpace(pid) == "" {
		return false
	}
	if strings.EqualFold(exec.OS(), "windows") {
		res, err := exec.Run(ctx, driver.Command{
			Argv: []string{"tasklist", "/FI", "PID eq " + pid, "/NH"},
		})
		return err == nil && strings.Contains(res.Stdout, pid)
	}
	_, err := exec.Run(ctx, driver.Command{Argv: []string{"kill", "-0", pid}})
	return err == nil
}

func revertStressPID(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st hostStressState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok || strings.TrimSpace(st.PID) == "" {
		return nil
	}
	ex := env.Exec(h.Target.Host)
	if ex == nil {
		return nil
	}
	return ex.Kill(ctx, st.PID)
}

func queryPrometheusMax(ctx context.Context, env fault.Env, promURL, promQL string) (float64, bool, error) {
	if strings.TrimSpace(promURL) == "" || env.HTTP() == nil {
		return 0, false, nil
	}
	u := strings.TrimRight(promURL, "/") + "/api/v1/query?query=" + url.QueryEscape(promQL)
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
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return 0, false, err
	}
	if parsed.Status != "success" || len(parsed.Data.Result) == 0 {
		return 0, false, nil
	}
	valStr, ok := parsed.Data.Result[0].Value[1].(string)
	if !ok {
		return 0, false, nil
	}
	f, err := strconv.ParseFloat(valStr, 64)
	if err != nil {
		return 0, false, err
	}
	return f, true, nil
}
