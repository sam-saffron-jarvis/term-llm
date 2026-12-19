package agentwait

import (
	"context"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentctx"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

// RunningNext recommends a wait only the current host can honor. The stored
// notification preference alone cannot authorize a wake in the current turn.
func RunningNext(ctx context.Context, store session.AgentRunStore, run session.AgentRun, local bool) string {
	switch run.Status {
	case "awaiting_approval":
		return "Resolve the pending approval in the host UI before waiting."
	case "running_elsewhere":
		return "Another host owns this run; revisit in a later turn rather than polling or duplicating it."
	case "running", "queued":
		if !local {
			return "This run cannot be waited on here; revisit later rather than polling or duplicating it."
		}
	default:
		return ""
	}
	block := fmt.Sprintf("If you need this result now, block with wait_agent({\"agent_ids\":[%q],\"max_wait\":%d}); don't poll.", run.ID, DefaultWaitSeconds)
	if ctx.Err() != nil || agentctx.LifecycleRestricted(ctx) || run.ParentSessionID == "" || run.ParentSessionID != core.SessionIDFromContext(ctx) || run.WakeSuppressed || run.StopReason == "parent_stopped" || !run.CollectedAt.IsZero() || !run.NotifiedAt.IsZero() {
		return block
	}
	origin, ok := agentctx.QueueAgentOriginFromContext(ctx)
	interactive := ok && origin.SessionID == run.ParentSessionID && interactiveOrigin(origin.Origin) && agentctx.CompletionWake(ctx) != nil
	if _, durable := store.(session.AgentRunDeliveryStore); !durable || !agentwake.HostSupported(ctx, interactive) {
		return block
	}
	if interactive && run.NotifyWhenDone && interactiveOrigin(run.NotifyOrigin) {
		return "Continue non-overlapping work or yield; the host wakes you when this child finishes."
	}
	if session.AgentWatchStoreFrom(store) != nil {
		return "The host wakes you when all children finish. For an earlier or subset wake, use wait_agent mode watch, then yield."
	}
	return "The host wakes you when all children finish; continue non-overlapping work or yield."
}

func interactiveOrigin(origin string) bool {
	return origin == agentctx.QueueAgentOriginWeb || origin == agentctx.QueueAgentOriginTUI
}
