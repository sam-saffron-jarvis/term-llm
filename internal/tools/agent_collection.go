package tools

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentcollect"
)

type AgentCollectionScope = agentcollect.Scope

// WithAgentCollectionScope installs a provisional collection scope on ctx.
func WithAgentCollectionScope(ctx context.Context) (context.Context, *AgentCollectionScope) {
	return agentcollect.WithScope(ctx, agentcollect.Hooks{Terminal: agentTerminal, CommitLocal: commitLocalCollection})
}

var agentCollectionScope = agentcollect.ScopeFrom

// CommitAgentCollections durably collects every generation observed under the
// enclosing scope and marks local entries collected.
func CommitAgentCollections(ctx context.Context, store session.AgentRunStore) error {
	return agentcollect.Commit(ctx, store)
}

func commitLocalCollection(record session.AgentRun, at time.Time) {
	value, ok := processAgentEntries.Load(record.ID)
	if !ok {
		return
	}
	e := value.(*agentEntry)
	e.manager.mu.Lock()
	if e.record.ParentSessionID == record.ParentSessionID && e.record.RunGeneration == record.RunGeneration {
		if e.record.CollectedAt.IsZero() {
			e.record.CollectedAt = at
		}
	}
	e.manager.mu.Unlock()
	e.manager.releaseCollected(e)
}
