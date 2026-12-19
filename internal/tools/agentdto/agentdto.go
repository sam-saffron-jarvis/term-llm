package agentdto

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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
