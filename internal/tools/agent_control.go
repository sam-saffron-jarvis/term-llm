package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
	"github.com/term-llm/term-llm/internal/tools/agentwait"
)

const (
	WaitAgentToolName     = "wait_agent"
	ContinueAgentToolName = "continue_agent"
	CancelAgentToolName   = "cancel_agent"
	ListAgentsToolName    = "list_agents"
)

type agentControlTool struct {
	name  string
	spawn *SpawnAgentTool
}

func (t *agentControlTool) Spec() core.ToolSpec {
	props := map[string]any{}
	required := []string{}
	description := ""
	switch t.name {
	case WaitAgentToolName:
		props["agent_ids"] = map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Child session IDs to wait for"}
		props["max_wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600, "description": "Overall wait budget in seconds; 0 takes a snapshot"}
		props["return_when"] = map[string]any{"type": "string", "enum": []string{"all", "any"}, "description": "all waits for every requested agent (default); any returns when the first requested agent is terminal regardless of input order"}
		props["peek"] = map[string]any{"type": "boolean", "description": "Return current status metadata without waiting, collecting results, or returning media"}
		required = []string{"agent_ids"}
		description = "Wait for agents without cancelling them; returns their current status. Use return_when any for the first terminal child, or peek for non-destructive status."
	case ContinueAgentToolName:
		props["agent_id"] = map[string]any{"type": "string"}
		props["instructions"] = map[string]any{"type": "string", "description": "New instruction for a stopped agent, or steering for a running agent"}
		props["force"] = map[string]any{"type": "boolean", "description": "Force resumption despite possible concurrent work on another host; may duplicate side effects"}
		props["wait"] = map[string]any{"type": "integer", "minimum": 0, "maximum": 3600}
		required = []string{"agent_id"}
		description = "Steer a running agent or resume a stopped agent with a fresh turn budget."
	case CancelAgentToolName:
		props["agent_id"] = map[string]any{"type": "string"}
		required = []string{"agent_id"}
		description = "Cancel an agent and its active descendants; it may be resumed later."
	case ListAgentsToolName:
		props["status"] = map[string]any{
			"type":        "string",
			"description": "Optional status filter; omit or use \"all\" to list every agent.",
			"enum":        []string{"all", "queued", "running", "awaiting_approval", "completed", "turn_limit", "cancelled", "interrupted", "failed", "running_elsewhere"},
		}
		description = "List agents belonging to this parent session, including interrupted agents from earlier processes."
	}
	return core.ToolSpec{Name: t.name, Description: description, Schema: map[string]any{"type": "object", "properties": props, "required": required, "additionalProperties": false}}
}

// Preview names the agents a call targets; the tool name is already shown.
func (t *agentControlTool) Preview(args json.RawMessage) string {
	var a agentControlArgs
	if json.Unmarshal(args, &a) != nil {
		return ""
	}
	switch t.name {
	case WaitAgentToolName:
		return strings.Join(a.AgentIDs, ", ")
	case ListAgentsToolName:
		return a.Status
	}
	return a.AgentID
}

type agentControlArgs struct {
	AgentID      string   `json:"agent_id"`
	AgentIDs     []string `json:"agent_ids"`
	Instructions string   `json:"instructions"`
	Force        bool     `json:"force"`
	Wait         *int     `json:"wait"`
	MaxWait      int      `json:"max_wait"`
	ReturnWhen   string   `json:"return_when"`
	Peek         bool     `json:"peek"`
	Status       string   `json:"status"`
}

func (t *agentControlTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var a agentControlArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return agentControlError(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	parent := agentParent(ctx)
	if parent == "" {
		if provider, ok := t.spawn.snapshotLocalSpawnPolicy().runner.(interface{ ParentAgentSessionID() string }); ok {
			parent = provider.ParentAgentSessionID()
		}
	}
	if parent == "" {
		return agentControlError("agent lifecycle requires a parent session"), nil
	}
	var out core.ToolOutput
	switch t.name {
	case ListAgentsToolName:
		out = t.list(ctx, parent, a)
	case WaitAgentToolName:
		out = t.wait(ctx, parent, a)
	case CancelAgentToolName:
		out = t.cancel(ctx, parent, a)
	case ContinueAgentToolName:
		if agentLifecycleRestricted(ctx) {
			return agentControlError("This host lifecycle turn cannot continue child work."), nil
		}
		out = t.continueRun(ctx, parent, a)
	default:
		out = agentControlError("unknown agent control operation")
	}
	return out, nil
}

func (t *agentControlTool) list(ctx context.Context, parent string, a agentControlArgs) core.ToolOutput {
	records, err := t.spawn.manager.snapshot(ctx, parent)
	if err != nil {
		return agentControlError(err.Error())
	}
	filtered := make([]map[string]any, 0, len(records))
	for _, r := range records {
		if a.Status != "" && a.Status != "all" && r.Status != a.Status {
			continue
		}
		entry := map[string]any{
			"agent_id": r.ID, "agent_name": r.AgentName, "prompt_summary": session.TruncateSummary(r.Prompt),
			"status": r.Status, "stop_reason": r.StopReason,
			"resumable":  agentLifecyclePolicyFor(ctx, t.spawn.manager.store, r).Resumable,
			"turns_used": r.TurnsUsed, "last_activity": r.UpdatedAt,
			"collected": !r.CollectedAt.IsZero(), "current_tool": r.CurrentTool,
		}
		for key, value := range agentReceiptMetadataMap(r) {
			entry[key] = value
		}
		entry["turns_granted"] = r.TurnsGranted
		filtered = append(filtered, entry)
	}
	data, _ := json.Marshal(filtered)
	return core.TextOutput(string(data))
}

func (t *agentControlTool) wait(ctx context.Context, parent string, a agentControlArgs) core.ToolOutput {
	if len(a.AgentIDs) == 0 {
		return agentControlError("agent_ids is required")
	}
	if a.MaxWait < 0 || a.MaxWait > 3600 {
		return agentControlError("max_wait must be between 0 and 3600")
	}
	returnWhen := strings.TrimSpace(a.ReturnWhen)
	if returnWhen == "" {
		returnWhen = "all"
	}
	if returnWhen != "all" && returnWhen != "any" {
		return agentControlError("return_when must be all or any")
	}
	m := t.spawn.manager
	// Resolve every ID before waiting or collecting anything: an unknown ID
	// must not discard results (and media) already collected for earlier IDs,
	// which cannot be delivered again once their entries are released.
	for _, id := range a.AgentIDs {
		if _, _, err := m.get(ctx, id, parent); err != nil {
			return agentControlError(fmt.Sprintf("%s: %v", id, err))
		}
	}
	if a.Peek {
		return m.peek(ctx, parent, a.AgentIDs)
	}
	if returnWhen == "any" {
		return m.waitAny(ctx, parent, a.AgentIDs, a.MaxWait)
	}
	results := make([]json.RawMessage, 0, len(a.AgentIDs))
	// Media produced by detached children is only delivered when collected;
	// releaseCollected drops it afterwards, so carry it on this tool result.
	var media []core.MediaArtifact
	deadline := time.Now().Add(time.Duration(a.MaxWait) * time.Second)
	for _, id := range a.AgentIDs {
		record, e, err := m.get(ctx, id, parent)
		if err != nil {
			// Results already collected above cannot be delivered again;
			// report this entry's failure alongside them instead of dropping
			// the whole response.
			failure, _ := json.Marshal(map[string]string{"agent_id": id, "error": err.Error()})
			results = append(results, failure)
			continue
		}
		if e != nil && a.MaxWait > 0 {
			attached := m.attach(e, SubagentEventCallbackFromContext(ctx), core.CallIDFromContext(ctx))
			if remaining := time.Until(deadline); remaining > 0 {
				m.wait(ctx, e, remaining)
			}
			m.detach(e, attached)
			record, _, _ = m.get(ctx, id, parent)
		}
		agentwait.Observe(ctx, record, a.MaxWait > 0)
		out := m.deliver(ctx, record, e)
		results = append(results, json.RawMessage(out.Content))
		media = append(media, out.Media...)
	}
	data, _ := json.Marshal(results)
	out := core.TextOutput(string(data))
	out.Media = core.NormalizeMedia(media, nil)
	return out
}

func (m *agentManager) peek(ctx context.Context, parent string, ids []string) core.ToolOutput {
	results := make([]json.RawMessage, 0, len(ids))
	for _, id := range ids {
		record, _, err := m.get(ctx, id, parent)
		if err != nil {
			failure, _ := json.Marshal(map[string]string{"agent_id": id, "error": err.Error()})
			results = append(results, failure)
			continue
		}
		out := m.output(ctx, record, nil)
		var payload SpawnAgentResult
		if json.Unmarshal([]byte(out.Content), &payload) != nil {
			payload = SpawnAgentResult{AgentID: id, Status: record.Status}
			applyAgentReceiptMetadata(&payload, record)
		}
		// Peek is status-only: no output, error text, or media are delivered and
		// nothing is collected or released.
		payload.Output = ""
		payload.Error = ""
		payload.Type = ""
		data, _ := json.Marshal(payload)
		results = append(results, json.RawMessage(data))
	}
	encoded, _ := json.Marshal(results)
	return core.TextOutput(string(encoded))
}

func (m *agentManager) waitAny(ctx context.Context, parent string, ids []string, maxWait int) core.ToolOutput {
	attachments := make(map[*agentEntry]*agentAttachment)
	detachAll := func() {
		for e, attached := range attachments {
			m.detach(e, attached)
		}
		attachments = make(map[*agentEntry]*agentAttachment)
	}
	defer detachAll()
	type waitAnyState struct {
		id     string
		record session.AgentRun
		entry  *agentEntry
		err    error
	}
	states := func() []waitAnyState {
		out := make([]waitAnyState, 0, len(ids))
		for _, id := range ids {
			record, e, err := m.get(ctx, id, parent)
			out = append(out, waitAnyState{id: id, record: record, entry: e, err: err})
		}
		return out
	}
	tryAttach := func(list []waitAnyState) {
		cb := SubagentEventCallbackFromContext(ctx)
		callID := core.CallIDFromContext(ctx)
		for _, state := range list {
			if state.err != nil || state.entry == nil || state.entry.finished() {
				continue
			}
			if _, exists := attachments[state.entry]; !exists {
				attachments[state.entry] = m.attach(state.entry, cb, callID)
			}
		}
	}
	selectTerminal := func(list []waitAnyState) (waitAnyState, bool) {
		var chosen waitAnyState
		found := false
		for _, state := range list {
			if state.err != nil || !agentTerminal(state.record.Status) {
				continue
			}
			if !found || state.record.UpdatedAt.Before(chosen.record.UpdatedAt) {
				chosen, found = state, true
			}
		}
		return chosen, found
	}
	deliverOne := func(state waitAnyState) core.ToolOutput {
		if state.err != nil {
			failure, _ := json.Marshal(map[string]string{"agent_id": state.id, "error": state.err.Error()})
			data, _ := json.Marshal([]json.RawMessage{failure})
			return core.TextOutput(string(data))
		}
		out := m.deliver(ctx, state.record, state.entry)
		data, _ := json.Marshal([]json.RawMessage{json.RawMessage(out.Content)})
		result := core.TextOutput(string(data))
		result.Media = core.NormalizeMedia(out.Media, nil)
		return result
	}
	deliverSnapshot := func(list []waitAnyState) core.ToolOutput {
		results := make([]json.RawMessage, 0, len(list))
		var media []core.MediaArtifact
		for _, state := range list {
			if state.err != nil {
				failure, _ := json.Marshal(map[string]string{"agent_id": state.id, "error": state.err.Error()})
				results = append(results, failure)
				continue
			}
			agentwait.Observe(ctx, state.record, maxWait > 0)
			out := m.deliver(ctx, state.record, state.entry)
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
			// A satisfied any-wait returns only its first terminal child. The
			// caller did not miss a wait on active siblings, so do not register
			// them as continuation/join evidence.
			detachAll()
			return deliverOne(chosen)
		}
		cases := []reflect.SelectCase{
			{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)},
			{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())},
		}
		seen := make(map[*agentEntry]bool)
		for _, state := range list {
			if state.err != nil || state.entry == nil || seen[state.entry] {
				continue
			}
			seen[state.entry] = true
			// Always select on done, even if it just closed between the record
			// snapshot and this select; a closed channel resnapshots immediately
			// instead of blocking behind slower siblings.
			cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(state.entry.done)})
		}
		if len(cases) == 2 {
			// Only remote or already-terminal records exist: never invent a blocking wait.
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

func agentTerminal(status string) bool { return agentrun.Terminal(status) }

func (t *agentControlTool) cancel(ctx context.Context, parent string, a agentControlArgs) core.ToolOutput {
	m := t.spawn.manager
	record, e, err := m.get(ctx, a.AgentID, parent)
	if err != nil {
		return agentControlError(err.Error())
	}
	if e != nil {
		e.cancel()
		m.wait(ctx, e, 5*time.Second)
		record, _, _ = m.get(ctx, a.AgentID, parent)
	}
	return m.output(ctx, record, e)
}

const agentRecoveryRestartPolicy = "A host lifecycle notice may continue only completed or turn_limit children; obtain explicit user confirmation in a subsequent turn to restart interrupted, cancelled, or failed work."

func (t *agentControlTool) continueRun(ctx context.Context, parent string, a agentControlArgs) core.ToolOutput {
	m := t.spawn.manager
	record, e, err := m.get(ctx, a.AgentID, parent)
	recovery := agentRecoveryNotice(ctx)
	if err != nil {
		if recovery {
			return agentControlError(agentRecoveryRestartPolicy)
		}
		return agentControlError(err.Error())
	}
	policy := agentLifecyclePolicyFor(ctx, m.store, record)
	if e != nil {
		switch record.Status {
		case "queued":
			out := agentOutput(record)
			var result SpawnAgentResult
			_ = json.Unmarshal([]byte(out.Content), &result)
			result.Next = "agent not started yet; retry continue_agent once running or wait_agent for completion"
			applyAgentReceiptPolicy(policy, record, &result)
			out.Content = marshalAgentResult(result)
			return out
		case "running", "awaiting_approval":
			if !policy.CanSteer {
				return agentControlError(agentRecoveryRestartPolicy)
			}
			return t.steer(record, e, a)
		}
	}
	if policy.restricted {
		return agentControlError(agentRecoveryRestartPolicy)
	}
	if recovery && !policy.CanContinue {
		return agentControlError(agentRecoveryRestartPolicy)
	}
	if record.Status == "running_elsewhere" && !a.Force {
		return agentControlError("agent may still be running on another process; pass force:true to risk duplicate side effects")
	}
	if record.Status == "failed" && !policy.CanContinue {
		return agentControlError("failed agent has no saved assistant/tool history; call spawn_agent again")
	}
	budget := t.spawn.config.DefaultTimeout
	if a.Wait != nil {
		budget = *a.Wait
	}
	if budget < 0 || budget > 3600 {
		return agentControlError("wait must be between 0 and 3600")
	}
	// Resumption only needs a remaining level; the agent already belongs to
	// this parent, so a changed allowed_agents list must not revoke it.
	if t.spawn.RemainingDepth() < 1 {
		return agentControlError("spawn depth budget exhausted (this agent may spawn 0 more levels)")
	}
	// Continuation uses this control's configured runner and depth, not mutable
	// manager fields: a script cell binds a frozen view of the shared service and
	// a later host rewiring must not retarget it.
	spawnPolicy := t.spawn.snapshotLocalSpawnPolicy()
	runner, depth := spawnPolicy.runner, spawnPolicy.depth
	if runner == nil {
		return agentControlError("agent runner unavailable")
	}
	resume := record.Started
	prompt := record.Prompt
	if !resume && strings.TrimSpace(a.Instructions) != "" {
		prompt += "\n\nAdditional instructions: " + a.Instructions
	}
	entry, startErr := m.start(ctx, record.AgentName, prompt, "", core.CallIDFromContext(ctx), SubagentEventCallbackFromContext(ctx), t.spawn.GetEventCallback(), runner, depth+1, resume, a.Instructions, record)
	if startErr != nil {
		return agentControlError(startErr.Error())
	}
	m.wait(ctx, entry, time.Duration(budget)*time.Second)
	m.detachInitial(entry)
	current, _, _ := m.get(ctx, a.AgentID, parent)
	agentwait.Observe(ctx, current, budget > 0)
	out := m.deliver(ctx, current, entry)
	if record.Status == "running_elsewhere" {
		out.Content = strings.TrimSuffix(out.Content, "}") + `,"warning":"possible duplicate side effects: another process may still be running"}`
	}
	return out
}

func (t *agentControlTool) steer(record session.AgentRun, e *agentEntry, a agentControlArgs) core.ToolOutput {
	runner := t.steerRunner(e)
	continuation, ok := runner.(AgentContinuation)
	if !ok {
		return agentControlError("runner does not support steering")
	}
	if strings.TrimSpace(a.Instructions) == "" {
		return agentControlError("instructions required to steer a running agent")
	}
	id, disposition := continuation.SteerAgent(a.AgentID, a.Instructions)
	result := map[string]any{
		"agent_id": a.AgentID, "status": record.Status, "steering_id": id,
		"intervention_disposition": disposition, "resumable": false,
		"next": fmt.Sprintf("wait_agent({\"agent_ids\":[%q]})", a.AgentID),
	}
	for key, value := range agentReceiptMetadataMap(record) {
		result[key] = value
	}
	if disposition == "undelivered" {
		result["next"] = fmt.Sprintf("instruction was NOT delivered; call continue_agent({\"agent_id\":%q,\"instructions\":%q}) again after the agent stops", a.AgentID, a.Instructions)
	}
	data, _ := json.Marshal(result)
	return core.TextOutput(string(data))
}

func agentControlError(message string) core.ToolOutput {
	out := core.TextOutput(message)
	out.IsError = true
	return out
}

// steerRunner selects the runner that owns the live child engine. A cell-bound
// view shares its child manager but freezes the admitted runner, so it must
// steer through that runner even if the host rewires the live tool. Controls
// from an unrelated manager still steer through the child's owning manager.
func (t *agentControlTool) steerRunner(e *agentEntry) SpawnAgentRunner {
	var bound SpawnAgentRunner
	if t.spawn != nil {
		bound = t.spawn.snapshotLocalSpawnPolicy().runner
	}
	var owner SpawnAgentRunner
	e.manager.mu.Lock()
	owner = e.manager.runner
	e.manager.mu.Unlock()
	if t.spawn != nil && t.spawn.manager == e.manager && bound != nil {
		return bound
	}
	if owner != nil {
		return owner
	}
	return bound
}
