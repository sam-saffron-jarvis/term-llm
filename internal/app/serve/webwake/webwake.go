package webwake

import (
	"context"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func Pending(ctx context.Context, store session.AgentRunDeliveryStore, parent string) (tools.PendingAgentWakeResult, error) {
	return tools.PendingAgentWake(ctx, store, parent)
}

// StillPending rechecks offered events and watches under the admission boundary.
func StillPending(ctx context.Context, store session.AgentRunDeliveryStore, parent string, offered []session.AgentRun, barrier bool, watches ...session.AgentWatchClaim) bool {
	var current []session.AgentRun
	var err error
	if len(watches) > 0 {
		wake, wakeErr := tools.PendingAgentWake(ctx, store, parent)
		if wakeErr != nil || (barrier && !wake.Barrier) {
			return false
		}
		current = wake.Events
		for _, claim := range watches {
			found := false
			for _, match := range wake.Watches {
				if match.Claim.WatchID == claim.WatchID {
					found = true
					break
				}
			}
			if !found {
				return false
			}
		}
	} else if barrier {
		current, err = tools.PendingAgentBarrier(ctx, store, parent)
	} else {
		current, err = tools.PendingAgentEvents(ctx, store, parent)
	}
	if err != nil {
		return false
	}
	for _, event := range offered {
		found := false
		for _, row := range current {
			if row.ID == event.ID && row.RunGeneration == event.RunGeneration {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return len(offered) > 0
}
