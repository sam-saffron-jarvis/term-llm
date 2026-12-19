package tools

import (
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/session"
)

type agentLifecyclePolicy struct {
	Resumable   bool
	CanContinue bool
	CanSteer    bool
	recovery    bool
	restricted  bool
}

// agentLifecyclePolicyFor is the single continuation policy shared by
// list_agents, lifecycle receipts and continue_agent. Recovery wake turns may
// steer a live sibling but cannot restart failed, cancelled, or interrupted
// work; restricted lifecycle reserve turns cannot mutate child work at all.
func agentLifecyclePolicyFor(ctx context.Context, store session.AgentRunStore, record session.AgentRun) agentLifecyclePolicy {
	policy := agentLifecyclePolicy{recovery: agentRecoveryNotice(ctx), restricted: agentLifecycleRestricted(ctx)}
	switch record.Status {
	case "completed", "turn_limit":
		policy.CanContinue = !policy.restricted
	case "cancelled", "interrupted":
		policy.CanContinue = !policy.restricted && !policy.recovery
	case "failed":
		policy.CanContinue = !policy.restricted && !policy.recovery && session.AgentRunResumable(ctx, store, record)
	case "running", "awaiting_approval":
		policy.CanSteer = !policy.restricted
	case "running_elsewhere":
		policy.CanContinue = !policy.restricted && !policy.recovery
		policy.Resumable = false
	}
	if record.Status != "running_elsewhere" {
		policy.Resumable = policy.CanContinue
	}
	return policy
}

func agentWakePolicy(record session.AgentRun) string {
	if record.NotifyWhenDone && record.NotifyOrigin != "" {
		return "eager"
	}
	if record.NotifyOrigin != "" {
		return "lifecycle"
	}
	return "none"
}

func applyAgentReceiptMetadata(result *SpawnAgentResult, record session.AgentRun) {
	if result == nil {
		return
	}
	result.Label = record.Label
	result.RunGeneration = record.RunGeneration
	result.ConfiguredModel = record.Model
	result.CWD = record.BaseDir
	result.TurnsGranted = record.TurnsGranted
	result.WakePolicy = agentWakePolicy(record)
}

func applyAgentReceiptPolicy(policy agentLifecyclePolicy, record session.AgentRun, result *SpawnAgentResult) {
	if result == nil {
		return
	}
	rawResumable := result.Resumable
	result.Resumable = policy.Resumable
	switch {
	case policy.restricted && (rawResumable || strings.Contains(result.Next, "continue_agent")):
		result.Next = "This lifecycle turn may collect results, but cannot start or continue child work."
	case policy.recovery && (record.Status == "failed" || record.Status == "cancelled" || record.Status == "interrupted") && (rawResumable || strings.Contains(result.Next, "continue_agent")):
		result.Next = "Obtain explicit human confirmation in a subsequent turn before restarting this work."
	case !policy.Resumable && strings.Contains(result.Next, "continue_agent"):
		result.Next = ""
	}
}

func agentReceiptMetadataMap(record session.AgentRun) map[string]any {
	fields := map[string]any{"wake_policy": agentWakePolicy(record)}
	if record.Label != "" {
		fields["label"] = record.Label
	}
	if record.RunGeneration != 0 {
		fields["run_generation"] = record.RunGeneration
	}
	if record.Model != "" {
		fields["configured_model"] = record.Model
	}
	if record.BaseDir != "" {
		fields["cwd"] = record.BaseDir
	}
	if record.TurnsGranted != 0 {
		fields["turns_granted"] = record.TurnsGranted
	}
	return fields
}
