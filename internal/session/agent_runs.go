package session

import (
	"context"
	"database/sql"
	"errors"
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
	// agentHandleSchemaV81 is part of the canonical fresh schema.
	agentHandleSchemaV81 = agentrundb.SchemaV81
	agentRunColumns      = agentrundb.Columns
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
	return agentrundb.ListPending(ctx, s.db, parent, s.hasAgentHandles)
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
	return agentrundb.Get(ctx, s.db, id, s.hasAgentHandles)
}

func (s *SQLiteStore) ListAgentRuns(ctx context.Context, parent string) ([]AgentRun, error) {
	return agentrundb.List(ctx, s.db, parent, s.hasAgentHandles)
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

// MigrateAgentHandlesV81 creates the per-parent handle reservation table.
func MigrateAgentHandlesV81(db sqliteutil.Executor) error { return agentrundb.MigrateHandlesV81(db) }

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

// ErrAgentHandlesUnsupported means the store cannot reserve handles; callers
// keep the existing ID-only path.
var ErrAgentHandlesUnsupported = errors.New("agent handles unsupported")

// AgentHandleStore mints and resolves compact handles in one parent's
// namespace. Handles are reserved with the initial run and never rebound.
type AgentHandleStore interface {
	CreateAgentRunWithHandle(context.Context, AgentRun, func() (string, error)) (string, error)
	ResolveAgentHandle(ctx context.Context, parent, handle string) (string, error)
}

// AgentRunLabelStore records an applied assignment on an exact generation.
type AgentRunLabelStore interface {
	SetAgentRunLabel(ctx context.Context, id string, generation int64, label string) error
}

// ValidAgentHandle reports whether s has the exact host-minted handle form.
func ValidAgentHandle(s string) bool { return agentrundb.ValidHandle(s) }

// NewAgentHandle draws one uniformly random handle candidate.
func NewAgentHandle() (string, error) { return agentrundb.NewHandle() }

func (s *SQLiteStore) CreateAgentRunWithHandle(ctx context.Context, run AgentRun, next func() (string, error)) (string, error) {
	if !s.hasAgentHandles || s.ReadOnly() {
		return "", ErrAgentHandlesUnsupported
	}
	return agentrundb.CreateWithHandle(ctx, s.db, run, next)
}

func (s *SQLiteStore) ResolveAgentHandle(ctx context.Context, parent, handle string) (string, error) {
	if !s.hasAgentHandles {
		return "", sql.ErrNoRows
	}
	return agentrundb.ResolveHandle(ctx, s.db, parent, handle)
}

func (s *SQLiteStore) SetAgentRunLabel(ctx context.Context, id string, generation int64, label string) error {
	return agentrundb.SetLabel(ctx, s.db, id, generation, label)
}
