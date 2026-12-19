package faults

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/fault"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// NetworkDegradation injects scoped latency and connection resets via Toxiproxy (or Linux netem).
type NetworkDegradation struct{}

type netDegradationState struct {
	Backend     string   `json:"backend"`
	ProxyHost   string   `json:"proxy_host,omitempty"`
	APIURL      string   `json:"api_url,omitempty"`
	ProxyName   string   `json:"proxy_name,omitempty"`
	ToxicNames  []string `json:"toxic_names,omitempty"`
	NetemIface  string   `json:"netem_iface,omitempty"`
	NetemHandle string   `json:"netem_handle,omitempty"`
}

func (NetworkDegradation) Type() string  { return "network_degradation" }
func (NetworkDegradation) Scope() string { return fault.ScopeInfra }

func (NetworkDegradation) Validate(params map[string]any, target inventory.TargetRef) error {
	backend, _ := fault.ParamString(params, "backend", "toxiproxy")
	switch backend {
	case "toxiproxy":
		if target.Network == nil || target.Network.Proxy == "" || target.Network.ProxyName == "" {
			return fmt.Errorf("target %q missing network.proxy / network.proxy_name for toxiproxy backend", target.Name)
		}
	case "netem":
		iface, _ := fault.ParamString(params, "iface", "")
		port, _ := fault.ParamInt(params, "port", 0)
		if iface == "" || port <= 0 {
			return fmt.Errorf("netem backend requires iface and port > 0")
		}
	default:
		return fmt.Errorf("unknown network_degradation backend %q", backend)
	}
	lat, _ := fault.ParamInt(params, "latency_ms", 0)
	resetTox, _ := fault.ParamFloat(params, "reset_toxicity", 0)
	if lat <= 0 && resetTox <= 0 {
		return errors.New("network_degradation requires latency_ms > 0 or reset_toxicity > 0")
	}
	if resetTox < 0 || resetTox > 1 {
		return fmt.Errorf("reset_toxicity must be in [0, 1], got %v", resetTox)
	}
	return nil
}

func (NetworkDegradation) Plan(target inventory.TargetRef, params map[string]any) ([]fault.PlannedAction, error) {
	backend, _ := fault.ParamString(params, "backend", "toxiproxy")
	lat, _ := fault.ParamInt(params, "latency_ms", 200)
	jitter, _ := fault.ParamInt(params, "jitter_ms", 50)
	resetTox, _ := fault.ParamFloat(params, "reset_toxicity", 0.15)
	if backend == "netem" {
		iface, _ := fault.ParamString(params, "iface", "eth0")
		port, _ := fault.ParamInt(params, "port", 8081)
		return []fault.PlannedAction{{
			Driver:      "exec",
			Host:        target.Host,
			Description: fmt.Sprintf("add port-scoped tc netem on %s:%d (%dms)", iface, port, lat),
			Argv:        []string{"tc", "qdisc", "add", "dev", iface, "root", "handle", "1:", "prio"},
		}}, nil
	}
	proxyName := target.Name
	if target.Network != nil && target.Network.ProxyName != "" {
		proxyName = target.Network.ProxyName
	}
	return []fault.PlannedAction{{
		Driver:      "http",
		Host:        target.Host,
		Description: fmt.Sprintf("add toxiproxy latency=%dms+/-%dms reset_toxicity=%.2f on %s", lat, jitter, resetTox, proxyName),
		Method:      http.MethodPost,
		URL:         fmt.Sprintf("/proxies/%s/toxics", proxyName),
	}}, nil
}

func (NetworkDegradation) Capture(_ context.Context, env fault.Env, h *fault.Handle) error {
	backend, _ := fault.ParamString(h.Params, "backend", "toxiproxy")
	if backend == "netem" {
		iface, _ := fault.ParamString(h.Params, "iface", "")
		if env.Exec(h.Target.Host) == nil || !strings.EqualFold(env.Exec(h.Target.Host).OS(), "linux") {
			return fmt.Errorf("netem backend requires linux host, got %q", h.Target.Host)
		}
		raw, err := encodeState(netDegradationState{
			Backend:     "netem",
			NetemIface:  iface,
			NetemHandle: "1:",
		})
		if err != nil {
			return err
		}
		h.State = raw
		return nil
	}

	if h.Target.Network == nil {
		return fmt.Errorf("target %q missing network proxy config", h.Target.Name)
	}
	svc, ok := env.Inventory().ServiceByName(h.Target.Network.Proxy)
	if !ok {
		return fmt.Errorf("proxy service %q not found in inventory", h.Target.Network.Proxy)
	}
	apiURL := strings.TrimRight(svc.Endpoints["api"], "/")
	if apiURL == "" {
		return fmt.Errorf("proxy service %q missing endpoints.api", svc.Name)
	}

	lat, _ := fault.ParamInt(h.Params, "latency_ms", 0)
	resetTox, _ := fault.ParamFloat(h.Params, "reset_toxicity", 0)
	suffix := sanitizeSuffix(h.ID)
	var toxics []string
	if lat > 0 {
		toxics = append(toxics, "chaos-latency-"+suffix)
	}
	if resetTox > 0 {
		toxics = append(toxics, "chaos-reset-"+suffix)
	}

	raw, err := encodeState(netDegradationState{
		Backend:    "toxiproxy",
		ProxyHost:  svc.Host,
		APIURL:     apiURL,
		ProxyName:  h.Target.Network.ProxyName,
		ToxicNames: toxics,
	})
	if err != nil {
		return err
	}
	h.State = raw
	return nil
}

func (NetworkDegradation) Inject(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st netDegradationState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok {
		return errors.New("network_degradation: missing captured state")
	}

	lat, _ := fault.ParamInt(h.Params, "latency_ms", 0)
	jitter, _ := fault.ParamInt(h.Params, "jitter_ms", 0)
	resetTox, _ := fault.ParamFloat(h.Params, "reset_toxicity", 0)

	if st.Backend == "netem" {
		return injectNetem(ctx, env.Exec(h.Target.Host), st.NetemIface, h.Params, lat, jitter, resetTox)
	}

	toxicsURL := fmt.Sprintf("%s/proxies/%s/toxics", st.APIURL, st.ProxyName)
	suffix := sanitizeSuffix(h.ID)
	if lat > 0 {
		body := map[string]any{
			"name":     "chaos-latency-" + suffix,
			"type":     "latency",
			"stream":   "downstream",
			"toxicity": 1.0,
			"attributes": map[string]any{
				"latency": lat,
				"jitter":  jitter,
			},
		}
		if _, err := doHTTPJSON(ctx, env, st.ProxyHost, http.MethodPost, toxicsURL, body, nil); err != nil {
			return err
		}
	}
	if resetTox > 0 {
		body := map[string]any{
			"name":     "chaos-reset-" + suffix,
			"type":     "reset_peer",
			"stream":   "downstream",
			"toxicity": resetTox,
			"attributes": map[string]any{
				"timeout": 0,
			},
		}
		if _, err := doHTTPJSON(ctx, env, st.ProxyHost, http.MethodPost, toxicsURL, body, nil); err != nil {
			return err
		}
	}
	return nil
}

func injectNetem(ctx context.Context, ex driver.Exec, iface string, params map[string]any, lat, jitter int64, lossRatio float64) error {
	port, _ := fault.ParamInt(params, "port", 8081)
	lossPct := fmt.Sprintf("%.1f%%", lossRatio*100.0)
	cmds := [][]string{
		{"tc", "qdisc", "add", "dev", iface, "root", "handle", "1:", "prio"},
		{"tc", "qdisc", "add", "dev", iface, "parent", "1:3", "handle", "30:", "netem",
			"delay", fmt.Sprintf("%dms", lat), fmt.Sprintf("%dms", jitter),
			"loss", lossPct},
		{"tc", "filter", "add", "dev", iface, "protocol", "ip", "parent", "1:0", "prio", "3",
			"u32", "match", "ip", "dport", strconv.FormatInt(port, 10), "0xffff", "flowid", "1:3"},
	}
	for _, argv := range cmds {
		if _, err := ex.Run(ctx, driver.Command{Argv: argv}); err != nil {
			return err
		}
	}
	return nil
}

func (NetworkDegradation) Verify(ctx context.Context, env fault.Env, h *fault.Handle) (fault.Evidence, error) {
	var st netDegradationState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok {
		return fault.Evidence{}, errors.New("network_degradation: missing captured state")
	}
	if st.Backend == "netem" {
		res, err := env.Exec(h.Target.Host).Run(ctx, driver.Command{Argv: []string{"tc", "qdisc", "show", "dev", st.NetemIface}})
		if err != nil || !strings.Contains(res.Stdout, "netem") {
			return fault.Evidence{}, fault.ErrNotYet
		}
		return fault.Evidence{Metrics: map[string]any{"backend": "netem", "iface": st.NetemIface}}, nil
	}

	var toxics []struct {
		Name     string  `json:"name"`
		Type     string  `json:"type"`
		Toxicity float64 `json:"toxicity"`
	}
	toxicsURL := fmt.Sprintf("%s/proxies/%s/toxics", st.APIURL, st.ProxyName)
	if _, err := doHTTPJSON(ctx, env, st.ProxyHost, http.MethodGet, toxicsURL, nil, &toxics); err != nil {
		return fault.Evidence{}, err
	}
	present := make(map[string]bool, len(toxics))
	for _, tx := range toxics {
		present[tx.Name] = true
	}
	for _, want := range st.ToxicNames {
		if !present[want] {
			return fault.Evidence{}, fault.ErrNotYet
		}
	}
	return fault.Evidence{
		Metrics: map[string]any{
			"backend":       "toxiproxy",
			"proxy":         st.ProxyName,
			"active_toxics": st.ToxicNames,
		},
	}, nil
}

func (NetworkDegradation) Revert(ctx context.Context, env fault.Env, h *fault.Handle) error {
	var st netDegradationState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok {
		return nil
	}
	if st.Backend == "netem" {
		if st.NetemIface == "" {
			return nil
		}
		ex := env.Exec(h.Target.Host)
		if ex == nil {
			return nil
		}
		_, _ = ex.Run(ctx, driver.Command{Argv: []string{"tc", "qdisc", "del", "dev", st.NetemIface, "root"}})
		return nil
	}
	if st.APIURL == "" || st.ProxyName == "" {
		return nil
	}
	var errs []error
	for _, name := range st.ToxicNames {
		u := fmt.Sprintf("%s/proxies/%s/toxics/%s", st.APIURL, st.ProxyName, name)
		status, err := doHTTPJSON(ctx, env, st.ProxyHost, http.MethodDelete, u, nil, nil)
		if err != nil && status != http.StatusNotFound {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (NetworkDegradation) TTL(h *fault.Handle) fault.TTLSpec {
	var st netDegradationState
	ok, err := decodeState(h.State, &st)
	if err != nil || !ok {
		return fault.TTLSpec{}
	}
	if st.Backend == "netem" && st.NetemIface != "" {
		return fault.TTLSpec{
			Native: false,
			Reaper: []fault.ReaperAction{{Argv: []string{"tc", "qdisc", "del", "dev", st.NetemIface, "root"}}},
		}
	}
	var actions []fault.ReaperAction
	for _, name := range st.ToxicNames {
		actions = append(actions, fault.ReaperAction{
			HTTP: &fault.HTTPAction{
				Method: http.MethodDelete,
				URL:    fmt.Sprintf("%s/proxies/%s/toxics/%s", st.APIURL, st.ProxyName, name),
			},
		})
	}
	return fault.TTLSpec{Native: false, Reaper: actions}
}

func sanitizeSuffix(id string) string {
	s := strings.NewReplacer("/", "-", "\\", "-", ":", "-", " ", "-").Replace(id)
	if len(s) > 24 {
		return s[len(s)-24:]
	}
	if s == "" {
		return "default"
	}
	return s
}
