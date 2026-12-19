package recorder

import (
	"context"
	"strings"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

const SchemaVersion = "1.0"

// Terminal experiment statuses for ground-truth.jsonl.
const (
	StatusCompleted         = "completed"
	StatusEffectNotVerified = "effect_not_verified"
	StatusInjectFailed      = "inject_failed"
	StatusAborted           = "aborted"
	StatusSkippedUnhealthy  = "skipped_unhealthy"
	StatusContaminated      = "contaminated"
	StatusRevertedByRecover = "reverted_by_recover"
	StatusDryRun            = "dry_run"
)

// Record is the canonical per-experiment output line in ground-truth.jsonl.
type Record struct {
	SchemaVersion    string            `json:"schema_version"`
	RunID            string            `json:"run_id"`
	ExperimentID     string            `json:"experiment_id"`
	ScenarioID       string            `json:"scenario_id"`
	Variant          string            `json:"variant"`
	RepeatIndex      int               `json:"repeat_index"`
	Mode             string            `json:"mode"`
	Seed             int64             `json:"seed"`
	Inventory        string            `json:"inventory"`
	InventorySHA256  string            `json:"inventory_sha256"`
	FaultType        string            `json:"fault_type"`
	Faults           []FaultRecord     `json:"faults"`
	TargetHosts      []string          `json:"target_hosts"`
	TargetNodeIDs    []string          `json:"target_node_ids,omitempty"`
	RequestedAt      *time.Time        `json:"requested_at,omitempty"`
	InjectedAt       *time.Time        `json:"injected_at,omitempty"`
	EffectVerifiedAt *time.Time        `json:"effect_verified_at,omitempty"`
	RevertedAt       *time.Time        `json:"reverted_at,omitempty"`
	Phases           PhaseWindows      `json:"phases"`
	RootCauseEntity  *EntityRef        `json:"root_cause_entity"`
	AffectedEntities []EntityRef       `json:"affected_entities"`
	ExpectedSymptoms []string          `json:"expected_symptoms"`
	RemediableBy     []string          `json:"remediable_by"`
	SideEffects      []SideEffect      `json:"side_effects"`
	HealthGate       HealthGateSummary `json:"health_gate"`
	CommandsExecuted []CommandAudit    `json:"commands_executed"`
	Status           string            `json:"status"`
	Error            string            `json:"error,omitempty"`
	Runner           RunnerMeta        `json:"runner"`
}

// FaultRecord captures per-fault timing, targets, parameters, and verification evidence.
type FaultRecord struct {
	FaultID          string                `json:"fault_id"`
	FaultType        string                `json:"fault_type"`
	TargetHosts      []string              `json:"target_hosts"`
	Targets          []inventory.TargetRef `json:"targets"`
	Parameters       map[string]any        `json:"parameters,omitempty"`
	RequestedAt      *time.Time            `json:"requested_at,omitempty"`
	InjectedAt       *time.Time            `json:"injected_at,omitempty"`
	EffectVerifiedAt *time.Time            `json:"effect_verified_at,omitempty"`
	RevertedAt       *time.Time            `json:"reverted_at,omitempty"`
	Evidence         map[string]any        `json:"evidence,omitempty"`
	Status           string                `json:"status"`
	Error            string                `json:"error,omitempty"`
}

// PhaseWindows records the start/end bounds of baseline, fault, and recovery windows.
type PhaseWindows struct {
	Baseline *PhaseWindow `json:"baseline,omitempty"`
	Fault    *PhaseWindow `json:"fault,omitempty"`
	Recovery *PhaseWindow `json:"recovery,omitempty"`
}

// PhaseWindow is a single start..end UTC interval.
type PhaseWindow struct {
	Start time.Time `json:"start"`
	End   time.Time `json:"end"`
}

// EntityRef identifies a root-cause or affected infrastructure entity.
type EntityRef struct {
	Kind        string `json:"kind"`
	Service     string `json:"service,omitempty"`
	Host        string `json:"host"`
	NodeID      string `json:"node_id,omitempty"`
	Name        string `json:"name,omitempty"`
	ContainerID string `json:"container_id,omitempty"`
}

// SideEffect documents intentional secondary resource impacts (e.g. SCN-03 tmpfs cgroup charge).
type SideEffect struct {
	Kind      string  `json:"kind"`
	ApproxMiB float64 `json:"approx_mib,omitempty"`
	Reason    string  `json:"reason"`
}

// HealthGateSummary records pre- and post-experiment gate outcomes.
type HealthGateSummary struct {
	Pre  *GateCheckResult `json:"pre,omitempty"`
	Post *GateCheckResult `json:"post,omitempty"`
}

// GateCheckResult captures a single health-gate evaluation.
type GateCheckResult struct {
	Passed bool      `json:"passed"`
	At     time.Time `json:"at"`
	Reason string    `json:"reason,omitempty"`
}

// CommandAudit records a single driver invocation executed during an experiment.
type CommandAudit struct {
	At         time.Time `json:"at"`
	Phase      string    `json:"phase"`
	Driver     string    `json:"driver"`
	Host       string    `json:"host"`
	Argv       []string  `json:"argv,omitempty"`
	Method     string    `json:"method,omitempty"`
	URL        string    `json:"url,omitempty"`
	Status     int       `json:"status,omitempty"`
	ExitCode   int       `json:"exit_code,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	Error      string    `json:"error,omitempty"`
}

// RunnerMeta describes the chaos-runner build and controller host.
type RunnerMeta struct {
	Version        string `json:"version"`
	GitSHA         string `json:"git_sha"`
	ControllerHost string `json:"controller_host"`
	OS             string `json:"os"`
}

// RunManifest is written to runs/<run_id>/run.json at the start of a run.
type RunManifest struct {
	SchemaVersion   string     `json:"schema_version"`
	RunID           string     `json:"run_id"`
	StartedAt       time.Time  `json:"started_at"`
	Mode            string     `json:"mode"`
	Seed            int64      `json:"seed"`
	Shuffle         bool       `json:"shuffle"`
	Repeat          int        `json:"repeat"`
	DryRun          bool       `json:"dry_run"`
	Inventory       string     `json:"inventory"`
	InventorySHA256 string     `json:"inventory_sha256"`
	PlannedOrder    []string   `json:"planned_order"`
	Runner          RunnerMeta `json:"runner"`
}

// LifecycleEvent is streamed to events.jsonl for real-time observability.
type LifecycleEvent struct {
	At           time.Time `json:"at"`
	RunID        string    `json:"run_id"`
	ExperimentID string    `json:"experiment_id"`
	ScenarioID   string    `json:"scenario_id"`
	Variant      string    `json:"variant"`
	Event        string    `json:"event"`
	FaultID      string    `json:"fault_id,omitempty"`
	FaultType    string    `json:"fault_type,omitempty"`
	Detail       string    `json:"detail,omitempty"`
}

// Recorder consumes experiment lifecycle callbacks and emits ground-truth/telemetry outputs.
type Recorder interface {
	ExperimentStarted(ctx context.Context, r *Record) error
	FaultInjected(ctx context.Context, r *Record, f *FaultRecord) error
	FaultReverted(ctx context.Context, r *Record, f *FaultRecord) error
	ExperimentFinished(ctx context.Context, r *Record) error
	Close() error
}

// RedactCommandAudit strips secret-bearing flags or tokens before writing to ground-truth.jsonl.
func RedactCommandAudit(c CommandAudit) CommandAudit {
	if len(c.Argv) > 0 {
		redacted := make([]string, len(c.Argv))
		maskNext := false
		for i, a := range c.Argv {
			if maskNext {
				redacted[i] = "[REDACTED]"
				maskNext = false
				continue
			}
			lower := strings.ToLower(a)
			switch {
			case lower == "-i" || lower == "--token" || lower == "--password" || lower == "--api-key":
				redacted[i] = a
				maskNext = true
			case strings.Contains(lower, "authorization:") || strings.Contains(lower, "bearer ") || strings.Contains(lower, "token="):
				redacted[i] = "[REDACTED]"
			default:
				redacted[i] = a
			}
		}
		c.Argv = redacted
	}
	if strings.Contains(strings.ToLower(c.URL), "token=") {
		base, _, _ := strings.Cut(c.URL, "?")
		c.URL = base + "?[REDACTED]"
	}
	return c
}
