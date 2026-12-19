package fault

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/clock"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/driver"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/recorder"
)

// ErrNotYet indicates Verify ran cleanly but the fault effect is not yet observable.
var ErrNotYet = errors.New("fault effect not yet observable")

// Fault scope distinguishes generic DC infrastructure faults from demo app hooks.
const (
	ScopeInfra   = "infra"
	ScopeAppHook = "app_hook"
)

// ScopedFault is optionally implemented by Fault plugins to declare their target scope.
type ScopedFault interface {
	Scope() string
}

// PlannedAction describes a side-effect-free action preview produced by Fault.Plan.
type PlannedAction struct {
	Driver      string   `json:"driver"`
	Host        string   `json:"host"`
	Description string   `json:"description"`
	Argv        []string `json:"argv,omitempty"`
	Method      string   `json:"method,omitempty"`
	URL         string   `json:"url,omitempty"`
	Body        string   `json:"body,omitempty"`
}

// Evidence holds verification metrics and declared side effects returned by Fault.Verify.
type Evidence struct {
	Metrics     map[string]any        `json:"metrics,omitempty"`
	SideEffects []recorder.SideEffect `json:"side_effects,omitempty"`
}

// Env provides controlled driver, inventory, and clock access to Fault implementations.
type Env interface {
	Exec(host string) driver.Exec
	Docker(host string) driver.Docker
	HTTP() driver.HTTP
	Inventory() *inventory.Inventory
	Clock() clock.Clock
	PrometheusURL() string
}

// Fault is an atomic, crash-recoverable fault injection plugin.
type Fault interface {
	Type() string
	Validate(params map[string]any, target inventory.TargetRef) error
	Plan(target inventory.TargetRef, params map[string]any) ([]PlannedAction, error)
	Capture(ctx context.Context, env Env, h *Handle) error
	Inject(ctx context.Context, env Env, h *Handle) error
	Verify(ctx context.Context, env Env, h *Handle) (Evidence, error)
	Revert(ctx context.Context, env Env, h *Handle) error
	TTL(h *Handle) TTLSpec
}

// ParamFloat extracts a numeric parameter as float64.
func ParamFloat(params map[string]any, key string, fallback float64) (float64, bool) {
	if params == nil {
		return fallback, false
	}
	v, ok := params[key]
	if !ok || v == nil {
		return fallback, false
	}
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(n), 64); err == nil {
			return f, true
		}
	}
	return fallback, false
}

// ParamInt extracts an integer parameter.
func ParamInt(params map[string]any, key string, fallback int64) (int64, bool) {
	if params == nil {
		return fallback, false
	}
	v, ok := params[key]
	if !ok || v == nil {
		return fallback, false
	}
	switch n := v.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case float64:
		return int64(n), true
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(n), 10, 64); err == nil {
			return i, true
		}
	}
	return fallback, false
}

// ParamString extracts a string parameter.
func ParamString(params map[string]any, key, fallback string) (string, bool) {
	if params == nil {
		return fallback, false
	}
	v, ok := params[key]
	if !ok || v == nil {
		return fallback, false
	}
	if s, ok := v.(string); ok {
		return s, true
	}
	return fmt.Sprint(v), true
}

// ParamBool extracts a boolean parameter.
func ParamBool(params map[string]any, key string, fallback bool) (bool, bool) {
	if params == nil {
		return fallback, false
	}
	v, ok := params[key]
	if !ok || v == nil {
		return fallback, false
	}
	switch b := v.(type) {
	case bool:
		return b, true
	case string:
		if parsed, err := strconv.ParseBool(strings.TrimSpace(b)); err == nil {
			return parsed, true
		}
	}
	return fallback, false
}

// RemainingTTL computes a bounded duration string from env.Clock().Now() to h.Deadline.
func RemainingTTL(env Env, h *Handle) string {
	const maxTTL = 30 * time.Minute
	d := 2 * time.Minute
	if env != nil && env.Clock() != nil && !h.Deadline.IsZero() {
		rem := h.Deadline.Sub(env.Clock().Now())
		if rem > 0 {
			d = rem
		} else {
			d = 5 * time.Second
		}
	}
	if d < 5*time.Second {
		d = 5 * time.Second
	}
	if d > maxTTL {
		d = maxTTL
	}
	return d.Round(time.Second).String()
}
