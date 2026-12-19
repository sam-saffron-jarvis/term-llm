package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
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

func (t *agentControlTool) Spec() core.ToolSpec { return agentwait.Spec(t.name) }

// Preview counts the agents a call targets. Rows never print IDs or handles;
// interactive hosts swap in the children's labels when they know them.
func (t *agentControlTool) Preview(args json.RawMessage) string {
	if t.name == WaitAgentToolName {
		a, err := agentwait.DecodeArgs(args)
		if err != nil {
			return ""
		}
		count := "1 subagent"
		if n := len(a.AgentIDs); n != 1 {
			count = strconv.Itoa(n) + " subagents"
		}
		if a.Mode == "peek" || a.Mode == "watch" {
			return a.Mode + ": " + count
		}
		return count
	}
	var a agentControlArgs
	if json.Unmarshal(args, &a) != nil {
		return ""
	}
	if t.name == ListAgentsToolName {
		return a.Status
	}
	return "subagent"
}

type agentControlArgs = agentwait.ControlArgs

func (t *agentControlTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	parent := agentParent(ctx)
	if parent == "" {
		if provider, ok := t.spawn.snapshotLocalSpawnPolicy().runner.(interface{ ParentAgentSessionID() string }); ok {
			parent = provider.ParentAgentSessionID()
		}
	}
	if parent == "" {
		return agentControlError("agent lifecycle requires a parent session"), nil
	}
	if t.name == WaitAgentToolName {
		return t.wait(ctx, parent, args), nil
	}
	var a agentControlArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return agentControlError(fmt.Sprintf("invalid arguments: %v", err)), nil
	}
	var out core.ToolOutput
	switch t.name {
	case ListAgentsToolName:
		out = t.list(ctx, parent, a)
	case CancelAgentToolName:
		if failure := t.resolveTarget(ctx, parent, &a); failure != nil {
			return *failure, nil
		}
		out = t.cancel(ctx, parent, a)
	case ContinueAgentToolName:
		if agentLifecycleRestricted(ctx) {
			return agentControlError("This host lifecycle turn cannot continue child work."), nil
		}
		if a.Label != nil {
			if err := formatutil.ValidDisplayLabel(*a.Label); err != nil {
				return agentControlError(err.Error()), nil
			}
		}
		if failure := t.resolveTarget(ctx, parent, &a); failure != nil {
			if agentRecoveryNotice(ctx) {
				return agentControlError(agentRecoveryRestartPolicy), nil
			}
			return *failure, nil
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

// resolveTarget replaces an exact ID or handle with the canonical child ID.
func (t *agentControlTool) resolveTarget(ctx context.Context, parent string, a *agentControlArgs) *core.ToolOutput {
	ids, err := t.spawn.manager.resolveAgentRefs(ctx, parent, []string{a.AgentID})
	if err != nil {
		out := agentControlError(err.Error())
		return &out
	}
	a.AgentID = ids[0]
	return nil
}

func (t *agentControlTool) wait(ctx context.Context, parent string, raw json.RawMessage) core.ToolOutput {
	a, err := agentwait.DecodeArgs(raw)
	if err != nil {
		return agentControlError(fmt.Sprintf("invalid arguments: %v", err))
	}
	if len(a.AgentIDs) > 0 {
		if a.AgentIDs, err = t.spawn.manager.resolveAgentRefs(ctx, parent, a.AgentIDs); err != nil {
			return agentControlError(err.Error())
		}
	}
	out, err := agentwait.Wait(ctx, parent, a, &agentWaitHost{ctx: ctx, m: t.spawn.manager})
	if err != nil {
		return agentControlError(err.Error())
	}
	return out
}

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
		case "queued", "running", "awaiting_approval":
			if a.Label != nil && strings.TrimSpace(a.Instructions) == "" {
				return agentControlError("label requires nonblank instructions while the agent is queued or running; it was not changed")
			}
		}
		switch record.Status {
		case "queued":
			out := m.output(ctx, record, e)
			var result SpawnAgentResult
			if strings.TrimSpace(a.Instructions) != "" && json.Unmarshal([]byte(out.Content), &result) == nil {
				result.InterventionDisposition = InterventionUndelivered
				result.Next = "The agent has not started; your instructions were NOT delivered. Retry the correction with continue_agent once it is running." + retryLabelAdvice(a.Label)
				out.Content = marshalAgentResult(result)
			}
			return out
		case "running", "awaiting_approval":
			if !policy.CanSteer {
				return agentControlError(agentRecoveryRestartPolicy)
			}
			return t.steer(ctx, record, e, a)
		}
	}
	if policy.Restricted {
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
	entry, startErr := m.launch(ctx, record.AgentName, prompt, "", core.CallIDFromContext(ctx), SubagentEventCallbackFromContext(ctx), t.spawn.GetEventCallback(), runner, depth+1, resume, a.Instructions, record, normalizedLabel(a.Label))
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

func (t *agentControlTool) steer(ctx context.Context, record session.AgentRun, e *agentEntry, a agentControlArgs) core.ToolOutput {
	runner := t.steerRunner(e)
	continuation, ok := runner.(AgentContinuation)
	if !ok {
		return agentControlError("runner does not support steering")
	}
	if strings.TrimSpace(a.Instructions) == "" {
		return agentControlError("instructions required to steer a running agent")
	}
	var id, disposition string
	if label := normalizedLabel(a.Label); label != nil {
		acknowledged, ok := runner.(AgentAcknowledgedSteering)
		if !ok {
			return agentControlError("this host cannot confirm when steering is delivered, so it cannot change the label; nothing was sent. Retry without label.")
		}
		id, disposition = acknowledged.SteerAgentAcknowledged(a.AgentID, a.Instructions, e.manager.labelOnCommit(e, record.RunGeneration, *label))
	} else {
		id, disposition = continuation.SteerAgent(a.AgentID, a.Instructions)
	}
	if current, _, err := t.spawn.manager.get(ctx, a.AgentID, record.ParentSessionID); err == nil {
		record.Label = current.Label // effective assignment, which a consumed steer may have changed
	}
	result := map[string]any{
		"agent_id": a.AgentID, "status": record.Status, "steering_id": id,
		"intervention_disposition": disposition, "resumable": false,
		"next": agentwait.RunningNext(ctx, t.spawn.manager.store, record, true),
	}
	for key, value := range agentReceiptMetadataMap(record) {
		result[key] = value
	}
	if a.Label != nil && disposition == InterventionQueued {
		result["pending_label"] = *normalizedLabel(a.Label) // applied only once this instruction is consumed
	}
	if disposition == "undelivered" {
		result["next"] = fmt.Sprintf("instruction was NOT delivered; call continue_agent({\"agent_id\":%q,\"instructions\":%q}) again after the agent stops", a.AgentID, a.Instructions) + retryLabelAdvice(a.Label)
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
