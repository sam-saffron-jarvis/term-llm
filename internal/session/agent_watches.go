package session

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/session/agentwatch"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const (
	AgentWatchModeAll       = agentwatch.AgentWatchModeAll
	AgentWatchModeAny       = agentwatch.AgentWatchModeAny
	AgentWatchStatePending  = agentwatch.AgentWatchStatePending
	AgentWatchStateNotified = agentwatch.AgentWatchStateNotified
)

// AgentWatchTarget pins one explicit child generation at watch registration.
type AgentWatchTarget = agentwatch.AgentWatchTarget

// AgentWatch is a durable parent-scoped await_agents registration. It is
// independent from notification_awaited_agents, which remains turn-join
// ownership metadata rather than a watch table.
type AgentWatch = agentwatch.AgentWatch

// AgentWatchClaim names a watch whose offered generations are part of one
// lifecycle wake.
type AgentWatchClaim = agentwatch.AgentWatchClaim

// AgentWatchStore is the durable watch capability implemented by SQLiteStore.
type AgentWatchStore interface {
	CreateAgentWatch(context.Context, AgentWatch) error
	ListAgentWatches(context.Context, string) ([]AgentWatch, error)
	MarkAgentWatchNotified(context.Context, string, string, time.Time) (bool, error)
	RetireAgentWatch(context.Context, string, string) (bool, error)
}

func AsAgentWatchStore(store Store) AgentWatchStore {
	if logging, ok := store.(*LoggingStore); ok {
		return AsAgentWatchStore(logging.Store)
	}
	capability, _ := store.(AgentWatchStore)
	return capability
}

func AgentWatchStoreFrom(runStore AgentRunStore) AgentWatchStore {
	if runStore == nil {
		return nil
	}
	if capability, ok := runStore.(AgentWatchStore); ok {
		return capability
	}
	if store, ok := runStore.(Store); ok {
		return AsAgentWatchStore(store)
	}
	return nil
}

const agentWatchSchemaV80 = agentwatch.SchemaV80

// MigrateAgentWatchesV80 creates the durable await_agents watch tables.
func MigrateAgentWatchesV80(db sqliteutil.Executor) error { return agentwatch.Migrate(db) }

func (s *SQLiteStore) CreateAgentWatch(ctx context.Context, watch AgentWatch) error {
	return agentwatch.Create(ctx, s.db, watch)
}

func (s *SQLiteStore) ListAgentWatches(ctx context.Context, parent string) ([]AgentWatch, error) {
	return agentwatch.List(ctx, s.db, parent)
}

func (s *SQLiteStore) MarkAgentWatchNotified(ctx context.Context, watchID, parent string, at time.Time) (bool, error) {
	return agentwatch.MarkNotified(ctx, s.db, watchID, parent, at)
}

func (s *SQLiteStore) RetireAgentWatch(ctx context.Context, watchID, parent string) (bool, error) {
	return agentwatch.Retire(ctx, s.db, watchID, parent)
}

func (s *SQLiteStore) SuppressAgentWatches(ctx context.Context, parent string) error {
	return agentwatch.Suppress(ctx, s.db, parent)
}
