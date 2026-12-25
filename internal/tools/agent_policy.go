package tools

import (
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentpolicy"
)

type agentLifecyclePolicy = agentpolicy.LifecyclePolicy

func agentLifecyclePolicyFor(ctx context.Context, store session.AgentRunStore, record session.AgentRun) agentLifecyclePolicy {
	return agentpolicy.For(record, agentRecoveryNotice(ctx), agentLifecycleRestricted(ctx), func() bool {
		return session.AgentRunResumable(ctx, store, record)
	})
}

var agentReceiptMetadataMap = agentpolicy.ReceiptMetadataMap

func applyAgentReceiptMetadata(result *SpawnAgentResult, record session.AgentRun) {
	if result == nil {
		return
	}
	result.ProviderActivity = record.ProviderActivity
	result.Label = record.Label
	result.Handle = record.Handle
	result.RunGeneration = record.RunGeneration
	result.ConfiguredModel = record.Model
	result.CWD = record.BaseDir
	result.TurnsGranted = record.TurnsGranted
	result.WakePolicy = agentpolicy.WakePolicy(record)
}

func applyAgentReceiptPolicy(policy agentLifecyclePolicy, record session.AgentRun, result *SpawnAgentResult) {
	if result == nil {
		return
	}
	rawResumable := result.Resumable
	result.Resumable = policy.Resumable
	switch {
	case policy.Restricted && (rawResumable || strings.Contains(result.Next, "continue_agent")):
		result.Next = "This lifecycle turn may collect results, but cannot start or continue child work."
	case policy.Recovery && (record.Status == "failed" || record.Status == "cancelled" || record.Status == "interrupted") && (rawResumable || strings.Contains(result.Next, "continue_agent")):
		result.Next = "Obtain explicit human confirmation in a subsequent turn before restarting this work."
	case !policy.Resumable && strings.Contains(result.Next, "continue_agent"):
		result.Next = ""
	}
}
