package scenario

import (
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	ExpectedAPIVersion = "chaos.ar-imms/v1"
	ExpectedKind       = "Scenario"

	ModeFull     = "full"
	ModeFastDemo = "fast-demo"
)

// Duration wraps time.Duration for ergonomic YAML string parsing (e.g. "10m", "90s").
type Duration struct {
	time.Duration
}

// UnmarshalYAML parses a Go duration string from YAML.
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar string, got %v", value.Kind)
	}
	if value.Value == "" || value.Value == "0" {
		d.Duration = 0
		return nil
	}
	parsed, err := time.ParseDuration(value.Value)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", value.Value, err)
	}
	d.Duration = parsed
	return nil
}

// MarshalYAML renders a Duration back to a Go duration string.
func (d Duration) MarshalYAML() (any, error) {
	return d.Duration.String(), nil
}

// Scenario is the declarative YAML specification of a chaos experiment.
type Scenario struct {
	APIVersion   string            `yaml:"apiVersion"`
	Kind         string            `yaml:"kind"`
	Metadata     Metadata          `yaml:"metadata"`
	Timeline     TimelineConfig    `yaml:"timeline"`
	Load         *LoadConfig       `yaml:"load,omitempty"`
	Faults       []FaultSpec       `yaml:"faults,omitempty"`
	Variants     []VariantSpec     `yaml:"variants,omitempty"`
	EffectChecks []EffectCheckSpec `yaml:"effect_checks,omitempty"`
	GroundTruth  GroundTruthSpec   `yaml:"ground_truth"`
	HealthGate   HealthGateSpec    `yaml:"health_gate,omitempty"`
}

// Metadata identifies a scenario.
type Metadata struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
}

// TimelineConfig declares phase durations for full and fast-demo modes.
type TimelineConfig struct {
	Full     PhaseDurations `yaml:"full"`
	FastDemo PhaseDurations `yaml:"fast-demo"`
}

// ForMode returns the PhaseDurations matching mode ("full" or "fast-demo").
func (t TimelineConfig) ForMode(mode string) (PhaseDurations, error) {
	switch mode {
	case ModeFull:
		return t.Full, nil
	case ModeFastDemo:
		return t.FastDemo, nil
	default:
		return PhaseDurations{}, fmt.Errorf("unknown mode %q: must be full or fast-demo", mode)
	}
}

// PhaseDurations specifies baseline, fault, and recovery window lengths.
type PhaseDurations struct {
	Baseline Duration `yaml:"baseline"`
	Fault    Duration `yaml:"fault"`
	Recovery Duration `yaml:"recovery"`
}

// LoadConfig declares optional edge-loadgen profiles for each phase.
type LoadConfig struct {
	Baseline *LoadProfileSpec `yaml:"baseline,omitempty"`
	Fault    *LoadProfileSpec `yaml:"fault,omitempty"`
	Recovery *LoadProfileSpec `yaml:"recovery,omitempty"`
}

// LoadProfileSpec mirrors edge-loadgen's Profile configuration in YAML.
type LoadProfileSpec struct {
	Shape        string   `yaml:"shape"`
	BaseRPS      float64  `yaml:"base_rps"`
	AmplitudeRPS float64  `yaml:"amplitude_rps,omitempty"`
	Period       Duration `yaml:"period,omitempty"`
	Concurrency  int      `yaml:"concurrency"`
	FailRate     float64  `yaml:"fail_rate"`
	PingRatio    float64  `yaml:"ping_ratio"`
	Seed         int64    `yaml:"seed,omitempty"`
}

// TargetSpec mirrors inventory.Selector fields in declarative scenario YAML.
type TargetSpec struct {
	Kind             string     `yaml:"kind"`
	MatchLabels      LabelMap   `yaml:"match_labels,omitempty"`
	MatchExpressions []ExprSpec `yaml:"match_expressions,omitempty"`
	Pick             string     `yaml:"pick,omitempty"`
	MinMatches       int        `yaml:"min_matches,omitempty"`
}

// LabelMap is a map of label keys to string values.
type LabelMap map[string]string

// ExprSpec represents a set-based label/tag selector expression.
type ExprSpec struct {
	Key      string   `yaml:"key"`
	Operator string   `yaml:"operator"`
	Values   []string `yaml:"values,omitempty"`
}

// FaultSpec describes a single fault to inject during the fault window.
type FaultSpec struct {
	ID         string         `yaml:"id"`
	Type       string         `yaml:"type"`
	Target     TargetSpec     `yaml:"target"`
	Params     map[string]any `yaml:"params,omitempty"`
	StartAfter Duration       `yaml:"start_after,omitempty"`
	Duration   Duration       `yaml:"duration,omitempty"`
	Verify     VerifySpec     `yaml:"verify,omitempty"`
}

// VerifySpec bounds how long the engine polls Fault.Verify.
type VerifySpec struct {
	Timeout  Duration `yaml:"timeout,omitempty"`
	Interval Duration `yaml:"interval,omitempty"`
}

// VariantSpec lets a single scenario (e.g. SCN-01) define multiple independent runs.
type VariantSpec struct {
	ID           string            `yaml:"id"`
	Name         string            `yaml:"name,omitempty"`
	Load         *LoadConfig       `yaml:"load,omitempty"`
	Faults       []FaultSpec       `yaml:"faults"`
	EffectChecks []EffectCheckSpec `yaml:"effect_checks,omitempty"`
	GroundTruth  *GroundTruthSpec  `yaml:"ground_truth,omitempty"`
	HealthGate   *HealthGateSpec   `yaml:"health_gate,omitempty"`
}

// EffectCheckSpec defines an additional post-inject verification probe.
type EffectCheckSpec struct {
	Type     string         `yaml:"type"`
	Target   TargetSpec     `yaml:"target,omitempty"`
	Endpoint string         `yaml:"endpoint,omitempty"`
	Samples  int            `yaml:"samples,omitempty"`
	Expect   map[string]any `yaml:"expect,omitempty"`
	Query    string         `yaml:"query,omitempty"`
	MinDelta float64        `yaml:"min_delta,omitempty"`
}

// GroundTruthSpec declares expected causal RCA labels resolved from the inventory.
type GroundTruthSpec struct {
	RootCause        *TargetSpec  `yaml:"root_cause,omitempty"`
	Affected         []TargetSpec `yaml:"affected,omitempty"`
	ExpectedSymptoms []string     `yaml:"expected_symptoms,omitempty"`
	RemediableBy     []string     `yaml:"remediable_by,omitempty"`
}

// HealthGateSpec references a health profile and optional per-scenario overrides.
type HealthGateSpec struct {
	Profile               string   `yaml:"profile,omitempty"`
	Timeout               Duration `yaml:"timeout,omitempty"`
	Interval              Duration `yaml:"interval,omitempty"`
	Consecutive           int      `yaml:"consecutive,omitempty"`
	MaxTempAboveBaselineC float64  `yaml:"max_temp_above_baseline_c,omitempty"`
	CooldownCheck         bool     `yaml:"cooldown_check,omitempty"`
}

// Instance is a flattened executable scenario+variant unit.
type Instance struct {
	ScenarioID   string
	ScenarioName string
	VariantID    string
	VariantName  string
	Timeline     TimelineConfig
	Load         *LoadConfig
	Faults       []FaultSpec
	EffectChecks []EffectCheckSpec
	GroundTruth  GroundTruthSpec
	HealthGate   HealthGateSpec
}
