package serve

import (
	"encoding/json"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

// maxAgentResultTargets bounds the children linked from one lifecycle result.
const maxAgentResultTargets = 8

// agentTargetEntry is point-in-time, metadata-only presentation for one child
// named by a persisted wait_agent or continue_agent receipt. Fields are
// allowlisted from that receipt: never output, errors, prompts or a live
// lookup, so a later relabel cannot repaint history.
type agentTargetEntry struct {
	AgentID                 string `json:"agent_id"`
	Handle                  string `json:"handle,omitempty"`
	Label                   string `json:"label,omitempty"`
	AgentName               string `json:"agent_name,omitempty"`
	RunGeneration           int64  `json:"run_generation,omitempty"`
	InterventionDisposition string `json:"intervention_disposition,omitempty"`
}

// agentResultTargets validates every child against this parent and keeps the
// receipt's original order. Results that are not lifecycle receipts, or name
// no child of this parent, project nothing.
func (s *serveServer) agentResultTargets(parentSessionID, name, content string) ([]string, []agentTargetEntry) {
	if name != tools.WaitAgentToolName && name != tools.ContinueAgentToolName {
		return nil, nil
	}
	type receipt struct {
		AgentID                 string `json:"agent_id"`
		SessionID               string `json:"session_id"`
		Handle                  string `json:"handle"`
		Label                   string `json:"label"`
		AgentName               string `json:"agent_name"`
		RunGeneration           int64  `json:"run_generation"`
		InterventionDisposition string `json:"intervention_disposition"`
	}
	var results []receipt
	if name == tools.WaitAgentToolName {
		if json.Unmarshal([]byte(content), &results) != nil {
			return nil, nil
		}
	} else {
		var result receipt
		if json.Unmarshal([]byte(content), &result) != nil {
			return nil, nil
		}
		results = append(results, result)
	}
	ids := make([]string, 0, min(len(results), maxAgentResultTargets))
	targets := make([]agentTargetEntry, 0, cap(ids))
	for _, result := range results {
		id := strings.TrimSpace(result.SessionID)
		if id == "" {
			id = strings.TrimSpace(result.AgentID)
		}
		id = s.validatedSpawnChildID(parentSessionID, id)
		if id == "" || slices.Contains(ids, id) {
			continue
		}
		ids = append(ids, id)
		target := agentTargetEntry{AgentID: id, Label: formatutil.NormalizeDisplayLabel(result.Label), RunGeneration: max(result.RunGeneration, 0)}
		if session.ValidAgentHandle(result.Handle) {
			target.Handle = result.Handle
		}
		target.AgentName = boundedWebSpawnAgentText(strings.TrimSpace(result.AgentName), 256, "…")
		switch result.InterventionDisposition {
		case tools.InterventionQueued, tools.InterventionConsumed, tools.InterventionUndelivered, tools.InterventionMixed:
			target.InterventionDisposition = result.InterventionDisposition
		}
		targets = append(targets, target)
		if len(ids) == maxAgentResultTargets {
			break
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, targets
}
