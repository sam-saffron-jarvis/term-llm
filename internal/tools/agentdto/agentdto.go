package agentdto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// SpawnAgentArgs are the arguments for the spawn_agent tool.
type SpawnAgentArgs struct {
	AgentName      string `json:"agent_name"`                 // Required: name of the agent to spawn
	Prompt         string `json:"prompt"`                     // Required: task/prompt for the sub-agent
	Label          string `json:"label,omitempty"`            // Optional short presentation label
	Timeout        int    `json:"timeout,omitempty"`          // Deprecated alias for wait (seconds)
	Wait           *int   `json:"wait,omitempty"`             // Time to wait, not a child deadline
	Model          string `json:"model,omitempty"`            // Optional: exact provider:model override
	CWD            string `json:"cwd,omitempty"`              // Optional: existing child working directory
	NotifyWhenDone bool   `json:"notify_when_done,omitempty"` // Reactivate parent session after completion
}

// SpawnAgentResult is the result returned by spawn_agent.
type SpawnAgentResult struct {
	AgentName       string    `json:"agent_name"`
	Output          string    `json:"output,omitempty"`
	Error           string    `json:"error,omitempty"`
	Type            string    `json:"type,omitempty"` // Error type for structured handling
	Duration        int64     `json:"duration_ms,omitempty"`
	SessionID       string    `json:"session_id,omitempty"` // Child session ID for inspector integration
	AgentID         string    `json:"agent_id,omitempty"`
	Handle          string    `json:"handle,omitempty"` // Compact address in the parent's namespace; never a canonical ID
	Label           string    `json:"label,omitempty"`
	RunGeneration   int64     `json:"run_generation,omitempty"`
	ConfiguredModel string    `json:"configured_model,omitempty"` // Configured override only; never a fabricated effective model
	CWD             string    `json:"cwd,omitempty"`
	TurnsGranted    int       `json:"turns_granted,omitempty"`
	WakePolicy      string    `json:"wake_policy,omitempty"`
	Status          string    `json:"status,omitempty"`
	Resumable       bool      `json:"resumable"`
	Next            string    `json:"next,omitempty"`
	Notice          string    `json:"notice,omitempty"` // Ignored-argument guidance
	TurnsUsed       int       `json:"turns_used,omitempty"`
	LastActivity    time.Time `json:"last_activity,omitempty"`
	CurrentTool     string    `json:"current_tool,omitempty"`
	// ProviderActivity is a live phase, not a change to lifecycle status.
	ProviderActivity string `json:"provider_activity,omitempty"`
	// Interventions records corrections a human made to this delegated run while
	// it was executing. They are local corrections inside the assignment this
	// call already made; they never redefine the assignment itself.
	Interventions []string `json:"interventions,omitempty"`
	// InterventionDisposition is queued, consumed, undelivered, or mixed.
	InterventionDisposition string `json:"intervention_disposition,omitempty"`
	// CancelledByUser separates a human stop from an execution failure.
	CancelledByUser bool `json:"cancelled_by_user,omitempty"`
}

// Interventions carry a delivery disposition because queue acceptance is not
// proof of consumption. A child can finish, fail, or be cancelled between the
// moment a correction is accepted and the moment the agent could act on it.
const (
	// InterventionQueued means accepted by the child engine but not yet observed
	// entering the conversation.
	InterventionQueued = "queued"
	// InterventionConsumed means the child engine committed it into the run.
	InterventionConsumed = "consumed"
	// InterventionUndelivered means the run ended before the child could act.
	InterventionUndelivered = "undelivered"
	// InterventionMixed means some corrections were consumed and some were not.
	InterventionMixed = "mixed"
)

// Parse decodes spawn_agent result JSON into T and rejects payloads with no recognized fields.
func Parse[T any](content string, recognized func(*T) bool) (T, error) {
	content = strings.TrimSpace(content)
	var zero T
	if content == "" {
		return zero, errors.New("empty spawn_agent result")
	}
	var result T
	if err := json.Unmarshal([]byte(content), &result); err != nil {
		return zero, fmt.Errorf("decode spawn_agent result: %w", err)
	}
	if recognized == nil || !recognized(&result) {
		return zero, errors.New("spawn_agent result has no recognized fields")
	}
	return result, nil
}

// RunResult contains the output from a sub-agent run.
type RunResult struct {
	Output    string // Text output from the agent
	SessionID string // Child session ID for inspector integration (empty if session tracking disabled)
	// Interventions and their aggregate disposition are reported by hosts that
	// can steer a live child. Hosts without that capability leave them empty.
	Interventions           []string
	InterventionDisposition string
	CancelledByUser         bool
}
