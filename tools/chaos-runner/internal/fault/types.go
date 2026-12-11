package fault

import (
	"encoding/json"
	"time"

	"github.com/AR-IMMS/ar-imms-infra/tools/chaos-runner/internal/inventory"
)

// HandlePhase tracks the lifecycle phase of an injected fault handle in the WAL.
type HandlePhase string

const (
	PhasePlanned   HandlePhase = "planned"
	PhaseCaptured  HandlePhase = "captured"
	PhaseInjecting HandlePhase = "injecting"
	PhaseInjected  HandlePhase = "injected"
	PhaseReverting HandlePhase = "reverting"
	PhaseReverted  HandlePhase = "reverted"
)

// Handle is the serializable crash-recovery record for a single fault target.
type Handle struct {
	ID           string              `json:"id"`
	RunID        string              `json:"run_id"`
	ExperimentID string              `json:"experiment_id"`
	FaultID      string              `json:"fault_id"`
	FaultType    string              `json:"fault_type"`
	Target       inventory.TargetRef `json:"target"`
	Params       map[string]any      `json:"params,omitempty"`
	State        json.RawMessage     `json:"state,omitempty"`
	Phase        HandlePhase         `json:"phase"`
	Deadline     time.Time           `json:"deadline"`
	CreatedAt    time.Time           `json:"created_at"`
}

// HTTPAction describes a host-local HTTP call executed by a target-side reaper.
type HTTPAction struct {
	Method string            `json:"method"`
	URL    string            `json:"url"`
	Body   string            `json:"body,omitempty"`
	Header map[string]string `json:"header,omitempty"`
}

// ReaperAction is either a host-local CLI command or HTTP call for dead-man reversion.
type ReaperAction struct {
	Argv []string    `json:"argv,omitempty"`
	HTTP *HTTPAction `json:"http,omitempty"`
}

// TTLSpec describes how a fault self-terminates if the controller dies.
type TTLSpec struct {
	Native bool
	Reaper []ReaperAction
}
