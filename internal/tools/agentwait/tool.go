package agentwait

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentpolicy"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
)

const (
	WaitToolName     = "wait_agent"
	ContinueToolName = "continue_agent"
	CancelToolName   = "cancel_agent"
	ListToolName     = "list_agents"
	AwaitToolName    = "await_agents"
)

// Spec returns the schema for one agent lifecycle control tool.
func Spec(name string) core.ToolSpec {
	props := map[string]any{}
	required := []string{}
	description := ""
	switch name {
	case WaitToolName:
		props["agent_ids"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Child session IDs to wait for"}
		props["max_wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600, "description": "Overall wait budget in seconds; 0 takes a snapshot"}
		props["return_when"] = map[string]any{"type": "string", "enum": []string{"all", "any"}, "description": "all waits for every requested agent (default); any returns when the first uncollected requested agent is terminal regardless of input order; already-collected targets are skipped while others remain active, and an all-collected request returns a non-waiting snapshot"}
		props["peek"] = map[string]any{"type": "boolean", "description": "Return current status metadata without waiting, collecting results, or returning media"}
		required = []string{"agent_ids"}
		description = "Wait for agents without cancelling them; returns their current status. Use return_when any for the first uncollected terminal child, or peek for non-destructive status."
	case ContinueToolName:
		props["agent_id"] = map[string]any{"type": "string"}
		props["instructions"] = map[string]any{"type": "string", "description": "New instruction for a stopped agent, or steering for a running agent"}
		props["force"] = map[string]any{"type": "boolean", "description": "Force resumption despite possible concurrent work on another host; may duplicate side effects"}
		props["wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600}
		required = []string{"agent_id"}
		description = "Steer a running agent or resume a stopped agent with a fresh turn budget."
	case CancelToolName:
		props["agent_id"] = map[string]any{"type": "string"}
		required = []string{"agent_id"}
		description = "Cancel an agent and its active descendants; it may be resumed later."
	case AwaitToolName:
		props["agent_ids"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Child session IDs to watch at their current run generations"}
		props["mode"] = map[string]any{"type": "string", "enum": []string{"all", "any"}, "description": "all wakes when every target is resolved (default); any wakes when the first target is resolved"}
		props["fail_fast"] = map[string]any{"type": "boolean", "description": "For mode all, wake when any target reaches a non-success terminal status without waiting for the others"}
		props["note"] = map[string]any{"type": "string", "description": "Optional note (up to 1000 characters) echoed in the durable completion notice"}
		required = []string{"agent_ids"}
		description = "Register a durable watch on child runs and return immediately. The host wakes this parent session through a lifecycle notice when the watch is satisfied; use wait_agent to collect results after waking."
	case ListToolName:
		props["status"] = map[string]any{
			"type":        "string",
			"description": "Optional status filter; omit or use \"all\" to list every agent.",
			"enum":        []string{"all", "queued", "running", "awaiting_approval", "completed", "turn_limit", "cancelled", "interrupted", "failed", "running_elsewhere"},
		}
		description = "List agents belonging to this parent session, including interrupted agents from earlier processes."
	}
	return core.ToolSpec{Name: name, Description: description, Schema: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}}
}

// State is one wait target snapshot. Handle is an opaque host entry.
type State struct {
	ID     string
	Record session.AgentRun
	Handle any
	Done   <-chan struct{}
	Err    error
}

// Host supplies tools-package child state to wait operations.
type Host interface {
	Snapshot(ctx context.Context, parent string, ids []string) []State
	Attach(handle any) any
	Detach(handle any, token any)
	Wait(ctx context.Context, handle any, budget time.Duration) bool
	Deliver(ctx context.Context, record session.AgentRun, handle any) core.ToolOutput
	Output(ctx context.Context, record session.AgentRun) core.ToolOutput
}

// ControlArgs are the arguments shared by the agent lifecycle control tools.
type ControlArgs struct {
	AgentID      string   `json:"agent_id"`
	AgentIDs     []string `json:"agent_ids"`
	Instructions string   `json:"instructions"`
	Force        bool     `json:"force"`
	Wait         *int     `json:"wait"`
	MaxWait      int      `json:"max_wait"`
	ReturnWhen   string   `json:"return_when"`
	Peek         bool     `json:"peek"`
	Mode         string   `json:"mode"`
	FailFast     bool     `json:"fail_fast"`
	Note         string   `json:"note"`
	Status       string   `json:"status"`
}

// WaitArgs are the wait_agent arguments interpreted by the package.
type WaitArgs struct {
	AgentIDs   []string
	MaxWait    int
	ReturnWhen string
	Peek       bool
}

// Wait implements wait_agent. A non-nil error is a validation error.
func Wait(ctx context.Context, parent string, a WaitArgs, h Host) (core.ToolOutput, error) {
	if len(a.AgentIDs) == 0 {
		return core.ToolOutput{}, fmt.Errorf("agent_ids is required")
	}
	if a.MaxWait < 0 || a.MaxWait > 3600 {
		return core.ToolOutput{}, fmt.Errorf("max_wait must be between 0 and 3600")
	}
	returnWhen := a.ReturnWhen
	if returnWhen == "" {
		returnWhen = "all"
	}
	if returnWhen != "all" && returnWhen != "any" {
		return core.ToolOutput{}, fmt.Errorf("return_when must be all or any")
	}
	list := h.Snapshot(ctx, parent, a.AgentIDs)
	for _, state := range list {
		if state.Err != nil {
			return core.ToolOutput{}, fmt.Errorf("%s: %v", state.ID, state.Err)
		}
	}
	if a.Peek {
		return Peek(ctx, parent, a.AgentIDs, h), nil
	}
	if returnWhen == "any" {
		return waitAny(ctx, parent, a.AgentIDs, a.MaxWait, h), nil
	}
	results := make([]json.RawMessage, 0, len(a.AgentIDs))
	var media []core.MediaArtifact
	deadline := time.Now().Add(time.Duration(a.MaxWait) * time.Second)
	for i, id := range a.AgentIDs {
		state := list[i]
		if state.Err != nil {
			failure, _ := json.Marshal(map[string]string{"agent_id": id, "error": state.Err.Error()})
			results = append(results, failure)
			continue
		}
		if state.Handle != nil && a.MaxWait > 0 {
			if remaining := time.Until(deadline); remaining > 0 {
				attached := h.Attach(state.Handle)
				h.Wait(ctx, state.Handle, remaining)
				if attached != nil {
					h.Detach(state.Handle, attached)
				}
			}
			snap := h.Snapshot(ctx, parent, []string{id})
			if len(snap) == 1 {
				state = snap[0]
			}
		}
		Observe(ctx, state.Record, a.MaxWait > 0)
		out := h.Deliver(ctx, state.Record, state.Handle)
		results = append(results, json.RawMessage(out.Content))
		media = append(media, out.Media...)
	}
	data, _ := json.Marshal(results)
	out := core.TextOutput(string(data))
	out.Media = core.NormalizeMedia(media, nil)
	return out, nil
}

func waitAny(ctx context.Context, parent string, ids []string, maxWait int, h Host) core.ToolOutput {
	attachments := make(map[any]any)
	detachAll := func() {
		for handle, token := range attachments {
			h.Detach(handle, token)
		}
		attachments = make(map[any]any)
	}
	defer detachAll()
	states := func() []State { return h.Snapshot(ctx, parent, ids) }
	tryAttach := func(list []State) {
		for _, state := range list {
			if state.Err != nil || state.Handle == nil || agentrun.Terminal(state.Record.Status) {
				continue
			}
			if _, exists := attachments[state.Handle]; exists {
				continue
			}
			if token := h.Attach(state.Handle); token != nil {
				attachments[state.Handle] = token
			}
		}
	}
	selectTerminal := func(list []State) (State, bool) {
		var chosen State
		found := false
		for _, state := range list {
			if state.Err != nil || !agentrun.Terminal(state.Record.Status) || !state.Record.CollectedAt.IsZero() {
				continue
			}
			if !found || state.Record.UpdatedAt.Before(chosen.Record.UpdatedAt) {
				chosen, found = state, true
			}
		}
		return chosen, found
	}
	hasActive := func(list []State) bool {
		for _, state := range list {
			if state.Err == nil && !agentrun.Terminal(state.Record.Status) {
				return true
			}
		}
		return false
	}
	deliverOne := func(state State) core.ToolOutput {
		if state.Err != nil {
			failure, _ := json.Marshal(map[string]string{"agent_id": state.ID, "error": state.Err.Error()})
			data, _ := json.Marshal([]json.RawMessage{failure})
			return core.TextOutput(string(data))
		}
		out := h.Deliver(ctx, state.Record, state.Handle)
		data, _ := json.Marshal([]json.RawMessage{json.RawMessage(out.Content)})
		result := core.TextOutput(string(data))
		result.Media = core.NormalizeMedia(out.Media, nil)
		return result
	}
	deliverSnapshot := func(list []State) core.ToolOutput {
		results := make([]json.RawMessage, 0, len(list))
		var media []core.MediaArtifact
		for _, state := range list {
			if state.Err != nil {
				failure, _ := json.Marshal(map[string]string{"agent_id": state.ID, "error": state.Err.Error()})
				results = append(results, failure)
				continue
			}
			out := h.Output(ctx, state.Record)
			if agentrun.Terminal(state.Record.Status) && !state.Record.CollectedAt.IsZero() {
				results = append(results, json.RawMessage(out.Content))
				continue
			}
			Observe(ctx, state.Record, maxWait > 0)
			out = h.Deliver(ctx, state.Record, state.Handle)
			results = append(results, json.RawMessage(out.Content))
			media = append(media, out.Media...)
		}
		data, _ := json.Marshal(results)
		result := core.TextOutput(string(data))
		result.Media = core.NormalizeMedia(media, nil)
		return result
	}
	if maxWait == 0 {
		list := states()
		if chosen, ok := selectTerminal(list); ok {
			return deliverOne(chosen)
		}
		return deliverSnapshot(list)
	}
	timer := time.NewTimer(time.Duration(maxWait) * time.Second)
	defer timer.Stop()
	for {
		list := states()
		tryAttach(list)
		if chosen, ok := selectTerminal(list); ok {
			// A satisfied any-wait returns only its first uncollected terminal
			// child. The caller did not miss a wait on active siblings, so do
			// not register them as continuation/join evidence.
			detachAll()
			return deliverOne(chosen)
		}
		if !hasActive(list) {
			// Every target is already a collected terminal (or failed to
			// resolve): return a non-waiting status snapshot instead of blocking.
			detachAll()
			return deliverSnapshot(list)
		}
		cases := []reflect.SelectCase{
			{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)},
			{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
		}
		seen := make(map[any]bool)
		for _, state := range list {
			if state.Err != nil || state.Handle == nil || state.Done == nil || agentrun.Terminal(state.Record.Status) || seen[state.Handle] {
				continue
			}
			seen[state.Handle] = true
			// Always select on done, even if it just closed between the record
			// snapshot and this select; a closed channel resnapshots immediately
			// instead of blocking behind slower siblings.
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(state.Done)})
		}
		if len(cases) == 2 {
			detachAll()
			return deliverSnapshot(list)
		}
		chosen, _, _ := reflect.Select(cases)
		if chosen == 0 || chosen == 1 {
			list = states()
			if picked, ok := selectTerminal(list); ok {
				detachAll()
				return deliverOne(picked)
			}
			// Timeout without any terminal result is an unresolved explicit
			// wait: deliverSnapshot records the still-running watched
			// generations as continuation evidence for the enclosing turn.
			detachAll()
			return deliverSnapshot(list)
		}
	}
}

// Peek returns status-only metadata without waiting, collecting, or returning media.
func Peek(ctx context.Context, parent string, ids []string, h Host) core.ToolOutput {
	results := make([]json.RawMessage, 0, len(ids))
	for _, state := range h.Snapshot(ctx, parent, ids) {
		if state.Err != nil {
			failure, _ := json.Marshal(map[string]string{"agent_id": state.ID, "error": state.Err.Error()})
			results = append(results, failure)
			continue
		}
		out := h.Output(ctx, state.Record)
		var payload map[string]json.RawMessage
		if json.Unmarshal([]byte(out.Content), &payload) != nil || payload == nil {
			payload = map[string]json.RawMessage{}
			payload["agent_name"], _ = json.Marshal("")
			payload["agent_id"], _ = json.Marshal(state.ID)
			payload["status"], _ = json.Marshal(state.Record.Status)
			payload["resumable"], _ = json.Marshal(false)
			payload["last_activity"] = json.RawMessage(`"0001-01-01T00:00:00Z"`)
			for key, value := range agentpolicy.ReceiptMetadataMap(state.Record) {
				payload[key], _ = json.Marshal(value)
			}
		}
		delete(payload, "output")
		delete(payload, "error")
		delete(payload, "type")
		data, _ := json.Marshal(payload)
		results = append(results, json.RawMessage(data))
	}
	encoded, _ := json.Marshal(results)
	return core.TextOutput(string(encoded))
}
