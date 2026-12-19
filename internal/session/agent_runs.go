package session

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/session/agentrundb"
	"github.com/term-llm/term-llm/internal/session/agentwatch"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// AgentRunDeliveryStore is implemented by durable stores able to reconcile
// pending parent-loop events across process restarts. Collection suppresses a
// pending wake without discarding the child's transcript or media.
type AgentRunDeliveryStore interface {
	AgentRunStore
	ListPendingAgentRuns(context.Context) ([]AgentRun, error)
	ListPendingAgentRunsForParent(context.Context, string) ([]AgentRun, error)
	MarkAgentRunNotified(context.Context, string, int64, time.Time) (bool, error)
	SuppressPendingAgentWakes(context.Context, string) error
	SuppressAgentWakesForTurn(context.Context, string, string) error
	SuppressAgentEvents(context.Context, []AgentRun) error
	CollectAgentRunGeneration(context.Context, string, int64, time.Time) error
}

func AsAgentRunDeliveryStore(store Store) AgentRunDeliveryStore {
	if logging, ok := store.(*LoggingStore); ok {
		return AsAgentRunDeliveryStore(logging.Store)
	}
	capability, _ := store.(AgentRunDeliveryStore)
	return capability
}

type AgentRunStore interface {
	PutAgentRun(context.Context, AgentRun) error
	GetAgentRun(context.Context, string) (AgentRun, error)
	ListAgentRuns(context.Context, string) ([]AgentRun, error)
	CollectAgentRun(context.Context, string, time.Time) error
}

// AsAgentRunStore resolves the optional capability through session logging
// wrappers without making unsupported stores appear persistent.
func AsAgentRunStore(store Store) AgentRunStore {
	if logging, ok := store.(*LoggingStore); ok {
		return AsAgentRunStore(logging.Store)
	}
	capability, _ := store.(AgentRunStore)
	return capability
}

// AgentRun is the durable subagent execution record defined in agentrundb.
type AgentRun = agentrundb.Run

const (
	agentRunSchemaV62 = agentrundb.SchemaV62
	agentRunSchemaV63 = agentrundb.SchemaV63
	agentRunColumns   = agentrundb.Columns
)

func scanAgentRun(row interface{ Scan(...any) error }) (AgentRun, error) {
	return agentrundb.Scan(row)
}

func (s *SQLiteStore) ListPendingAgentRuns(ctx context.Context) ([]AgentRun, error) {
	return s.listPendingAgentRuns(ctx, "")
}

func (s *SQLiteStore) ListPendingAgentRunsForParent(ctx context.Context, parent string) ([]AgentRun, error) {
	return s.listPendingAgentRuns(ctx, parent)
}

func (s *SQLiteStore) listPendingAgentRuns(ctx context.Context, parent string) ([]AgentRun, error) {
	return agentrundb.ListPending(ctx, s.db, parent)
}

func (s *SQLiteStore) MarkAgentRunNotified(ctx context.Context, id string, generation int64, at time.Time) (bool, error) {
	return agentrundb.MarkNotified(ctx, s.db, id, generation, at)
}

// SuppressPendingAgentWakes honors an explicit stop of the parent turn. Child
// results remain available to wait_agent; only automatic loop reactivation is
// suppressed, including an earlier completion racing the stop.
func (s *SQLiteStore) SuppressPendingAgentWakes(ctx context.Context, parent string) error {
	if err := agentrundb.SuppressPending(ctx, s.db, parent); err != nil {
		return err
	}
	if err := agentwatch.Suppress(ctx, s.db, parent); err != nil {
		return fmt.Errorf("suppress stopped parent agent watches: %w", err)
	}
	return nil
}

func (s *SQLiteStore) PutAgentRun(ctx context.Context, a AgentRun) error {
	return agentrundb.Put(ctx, s.db, a)
}

func (s *SQLiteStore) GetAgentRun(ctx context.Context, id string) (AgentRun, error) {
	return agentrundb.Get(ctx, s.db, id)
}

func (s *SQLiteStore) ListAgentRuns(ctx context.Context, parent string) ([]AgentRun, error) {
	return agentrundb.List(ctx, s.db, parent)
}

func (s *SQLiteStore) CollectAgentRun(ctx context.Context, id string, at time.Time) error {
	return agentrundb.Collect(ctx, s.db, id, at)
}

func (s *SQLiteStore) CollectAgentRunGeneration(ctx context.Context, id string, generation int64, at time.Time) error {
	return agentrundb.CollectGeneration(ctx, s.db, id, generation, at)
}

func (s *SQLiteStore) SuppressAgentWakesForTurn(ctx context.Context, parent, response string) error {
	return agentrundb.SuppressForTurn(ctx, s.db, parent, response)
}

func (s *SQLiteStore) SuppressAgentEvents(ctx context.Context, events []AgentRun) error {
	return agentrundb.SuppressEvents(ctx, s.db, events)
}

func MigrateAgentRunLabelV79(db sqliteutil.Executor) error { return agentrundb.MigrateLabelV79(db) }

func validateAgentWakeAdmissionTx(ctx context.Context, tx *sql.Tx, admission ResponseRunAdmission) error {
	offered := make([]agentwatch.OfferedEvent, 0, len(admission.AgentEvents))
	for _, event := range admission.AgentEvents {
		offered = append(offered, agentwatch.OfferedEvent{ID: event.ID, Generation: event.RunGeneration, Status: event.Status, StopReason: event.StopReason})
	}
	return agentwatch.ValidateWakeAdmissionTx(ctx, tx, agentwatch.WakeAdmission{
		SessionID: admission.SessionID, AgentEvents: offered, AgentBarrier: admission.AgentBarrier, AgentWatches: admission.AgentWatches,
	}, ErrSessionTurnOwned)
}
