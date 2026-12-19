package tools

import (
	"context"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentdelivery"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

type AgentWatchMatch = agentwake.AgentWatchMatch
type PendingAgentWakeResult = agentwake.PendingAgentWakeResult

var AgentWatchClaims = agentwake.WatchClaims
var AgentWatchList = agentwake.WatchList

func watchResolver() agentwake.Resolver {
	return agentwake.Resolver{
		Terminal:  agentTerminal,
		OwnerGone: agentRunOwnerGone,
		LocalRecord: func(id string) (session.AgentRun, bool) {
			value, ok := processAgentEntries.Load(id)
			if !ok {
				return session.AgentRun{}, false
			}
			e := value.(*agentEntry)
			e.manager.mu.Lock()
			record := e.record
			e.manager.mu.Unlock()
			return record, true
		},
	}
}

// PendingAgentWake is the single coalescing policy for list/deliver hosts.
func PendingAgentWake(ctx context.Context, store session.AgentRunDeliveryStore, parent string) (PendingAgentWakeResult, error) {
	return agentdelivery.PendingWake(ctx, store, parent, deliveryHooks())
}

func PendingAgentWatches(ctx context.Context, store session.AgentRunStore, parent string) ([]AgentWatchMatch, error) {
	return agentwake.PendingWatches(ctx, store, parent, watchResolver())
}

func PendingAgentWakes(ctx context.Context, store session.AgentRunStore, parent string) ([]AgentWatchMatch, error) {
	return PendingAgentWatches(ctx, store, parent)
}

func AcknowledgeAgentWatchesForParent(ctx context.Context, store session.AgentRunStore, parent string, claims []session.AgentWatchClaim) error {
	return agentwake.AcknowledgeWatchesForParent(ctx, store, parent, claims)
}

// AcknowledgeAgentWake acknowledges offered generations and satisfied watches.
func AcknowledgeAgentWake(ctx context.Context, store session.AgentRunDeliveryStore, parent string, events []session.AgentRun, watches []session.AgentWatchClaim) error {
	return agentdelivery.AcknowledgeWake(ctx, store, parent, events, watches, deliveryHooks())
}

// AgentWakeNeedsAcknowledgment reports whether a retry of durable settlement
// could still succeed for any offered event or watch.
func AgentWakeNeedsAcknowledgment(ctx context.Context, store session.AgentRunDeliveryStore, parent string, events []session.AgentRun, watches []session.AgentWatchClaim) bool {
	return agentdelivery.WakeNeedsAcknowledgment(ctx, store, parent, events, watches)
}

// ContextWithAgentWatchHost marks a host that can deliver durable watches.
func ContextWithAgentWatchHost(ctx context.Context) context.Context {
	return agentwake.ContextWithWatchHost(ctx)
}
