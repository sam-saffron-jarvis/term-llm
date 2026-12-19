package agentwatch

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

const (
	AgentWatchModeAll       = "all"
	AgentWatchModeAny       = "any"
	AgentWatchStatePending  = "pending"
	AgentWatchStateNotified = "notified"
)

// AgentWatchTarget pins one explicit child generation at watch registration.
type AgentWatchTarget struct {
	ChildSessionID string `json:"agent_id"`
	RunGeneration  int64  `json:"run_generation"`
	Position       int    `json:"-"`
}

// AgentWatch is a durable parent-scoped await_agents registration. It is
// independent from notification_awaited_agents, which remains turn-join
// ownership metadata rather than a watch table.
type AgentWatch struct {
	ID               string             `json:"watch_id"`
	ParentSessionID  string             `json:"parent_session_id"`
	ParentResponseID string             `json:"parent_response_id,omitempty"`
	Mode             string             `json:"mode"`
	FailFast         bool               `json:"fail_fast,omitempty"`
	Note             string             `json:"note,omitempty"`
	State            string             `json:"state"`
	OwnerInstanceID  string             `json:"owner_instance_id,omitempty"`
	WakeSuppressed   bool               `json:"wake_suppressed,omitempty"`
	CreatedAt        time.Time          `json:"created_at"`
	UpdatedAt        time.Time          `json:"updated_at"`
	NotifiedAt       time.Time          `json:"notified_at,omitempty"`
	Targets          []AgentWatchTarget `json:"targets"`
}

// AgentWatchClaim names a watch whose offered generations are part of one
// lifecycle wake. Admission and acknowledgement both recheck durable state.
type AgentWatchClaim struct {
	WatchID string `json:"watch_id"`
}

// OfferedEvent is the admission-relevant identity of one offered child event.
type OfferedEvent struct {
	ID         string
	Generation int64
	Status     string
	StopReason string
}

// SchemaV80 creates the durable await_agents watch tables.
const SchemaV80 = `
CREATE TABLE IF NOT EXISTS session_agent_watches (
 watch_id TEXT PRIMARY KEY,
 parent_session_id TEXT NOT NULL,
 parent_response_id TEXT NOT NULL DEFAULT '',
 mode TEXT NOT NULL,
 fail_fast INTEGER NOT NULL DEFAULT 0,
 note TEXT NOT NULL DEFAULT '',
 state TEXT NOT NULL DEFAULT 'pending',
 owner_instance_id TEXT NOT NULL DEFAULT '',
 wake_suppressed INTEGER NOT NULL DEFAULT 0,
 created_at DATETIME NOT NULL,
 updated_at DATETIME NOT NULL,
 notified_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_session_agent_watches_parent ON session_agent_watches(parent_session_id, state, updated_at);
CREATE TABLE IF NOT EXISTS session_agent_watch_targets (
 watch_id TEXT NOT NULL REFERENCES session_agent_watches(watch_id) ON DELETE CASCADE,
 position INTEGER NOT NULL,
 child_session_id TEXT NOT NULL,
 run_generation INTEGER NOT NULL,
 PRIMARY KEY(watch_id, child_session_id)
);
CREATE INDEX IF NOT EXISTS idx_session_agent_watch_targets_child ON session_agent_watch_targets(child_session_id, run_generation);
`

// Migrate creates the durable await_agents watch tables.
func Migrate(db sqliteutil.Executor) error {
	_, err := db.Exec(SchemaV80)
	return err
}

func Create(ctx context.Context, db *sql.DB, watch AgentWatch) error {
	if watch.ID == "" || watch.ParentSessionID == "" || len(watch.Targets) == 0 {
		return errors.New("session: invalid agent watch")
	}
	if watch.Mode == "" {
		watch.Mode = AgentWatchModeAll
	}
	if watch.Mode != AgentWatchModeAll && watch.Mode != AgentWatchModeAny {
		return fmt.Errorf("session: invalid agent watch mode %q", watch.Mode)
	}
	if watch.State == "" {
		watch.State = AgentWatchStatePending
	}
	if watch.State != AgentWatchStatePending {
		return fmt.Errorf("session: invalid new agent watch state %q", watch.State)
	}
	if watch.CreatedAt.IsZero() {
		watch.CreatedAt = time.Now()
	}
	if watch.UpdatedAt.IsZero() {
		watch.UpdatedAt = watch.CreatedAt
	}
	seenTargets := make(map[string]bool, len(watch.Targets))
	for _, target := range watch.Targets {
		if target.ChildSessionID == "" || seenTargets[target.ChildSessionID] {
			return errors.New("session: invalid or duplicate agent watch target")
		}
		seenTargets[target.ChildSessionID] = true
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin agent watch creation: %w", err)
	}
	defer tx.Rollback()
	notified := any(nil)
	if !watch.NotifiedAt.IsZero() {
		notified = watch.NotifiedAt
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO session_agent_watches(watch_id,parent_session_id,parent_response_id,mode,fail_fast,note,state,owner_instance_id,wake_suppressed,created_at,updated_at,notified_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		watch.ID, watch.ParentSessionID, watch.ParentResponseID, watch.Mode, watch.FailFast, watch.Note, watch.State, watch.OwnerInstanceID, watch.WakeSuppressed, watch.CreatedAt, watch.UpdatedAt, notified); err != nil {
		return fmt.Errorf("create agent watch: %w", err)
	}
	for i, target := range watch.Targets {
		position := target.Position
		if position == 0 && i == 0 {
			position = 0
		} else if position == 0 {
			position = i
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO session_agent_watch_targets(watch_id,position,child_session_id,run_generation) VALUES(?,?,?,?)`, watch.ID, position, target.ChildSessionID, target.RunGeneration); err != nil {
			return fmt.Errorf("create agent watch target: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit agent watch creation: %w", err)
	}
	return nil
}

func List(ctx context.Context, db *sql.DB, parent string) ([]AgentWatch, error) {
	rows, err := db.QueryContext(ctx, `SELECT watch_id,parent_session_id,parent_response_id,mode,fail_fast,note,state,owner_instance_id,wake_suppressed,created_at,updated_at,notified_at FROM session_agent_watches WHERE parent_session_id=? ORDER BY created_at, watch_id`, parent)
	if err != nil {
		return nil, fmt.Errorf("list agent watches: %w", err)
	}
	defer rows.Close()
	var watches []AgentWatch
	byID := make(map[string]int)
	for rows.Next() {
		var watch AgentWatch
		var notified sql.NullTime
		if err := rows.Scan(&watch.ID, &watch.ParentSessionID, &watch.ParentResponseID, &watch.Mode, &watch.FailFast, &watch.Note, &watch.State, &watch.OwnerInstanceID, &watch.WakeSuppressed, &watch.CreatedAt, &watch.UpdatedAt, &notified); err != nil {
			return nil, fmt.Errorf("scan agent watch: %w", err)
		}
		if notified.Valid {
			watch.NotifiedAt = notified.Time
		}
		byID[watch.ID] = len(watches)
		watches = append(watches, watch)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(watches) == 0 {
		return watches, nil
	}
	targetRows, err := db.QueryContext(ctx, `SELECT t.watch_id,t.position,t.child_session_id,t.run_generation FROM session_agent_watch_targets t JOIN session_agent_watches w ON w.watch_id=t.watch_id WHERE w.parent_session_id=? ORDER BY t.watch_id,t.position,t.child_session_id`, parent)
	if err != nil {
		return nil, fmt.Errorf("list agent watch targets: %w", err)
	}
	defer targetRows.Close()
	for targetRows.Next() {
		var watchID string
		var target AgentWatchTarget
		if err := targetRows.Scan(&watchID, &target.Position, &target.ChildSessionID, &target.RunGeneration); err != nil {
			return nil, fmt.Errorf("scan agent watch target: %w", err)
		}
		if index, ok := byID[watchID]; ok {
			watches[index].Targets = append(watches[index].Targets, target)
		}
	}
	return watches, targetRows.Err()
}

func MarkNotified(ctx context.Context, db *sql.DB, watchID, parent string, at time.Time) (bool, error) {
	result, err := db.ExecContext(ctx, markAgentWatchNotifiedSQL, at, at, watchID, parent)
	if err != nil {
		return false, fmt.Errorf("acknowledge agent watch: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

const markAgentWatchNotifiedSQL = `UPDATE session_agent_watches SET state='notified',notified_at=?,updated_at=?
WHERE watch_id=? AND parent_session_id=? AND state='pending' AND wake_suppressed=0
AND NOT EXISTS (SELECT 1 FROM session_agent_watch_targets t JOIN session_agent_runs r ON r.child_session_id=t.child_session_id
 WHERE t.watch_id=session_agent_watches.watch_id AND r.run_generation>t.run_generation)`

func Retire(ctx context.Context, db *sql.DB, watchID, parent string) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT 1 FROM session_agent_watches WHERE watch_id=? AND parent_session_id=? AND state='pending' AND wake_suppressed=0`, watchID, parent).Scan(&exists); errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_agent_watch_targets WHERE watch_id=?`, watchID); err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_agent_watches WHERE watch_id=? AND parent_session_id=? AND state='pending' AND wake_suppressed=0`, watchID, parent); err != nil {
		return false, err
	}
	return true, tx.Commit()
}

func Suppress(ctx context.Context, db *sql.DB, parent string) error {
	_, err := db.ExecContext(ctx, `WITH RECURSIVE tree(id) AS (
 SELECT ? UNION SELECT child_session_id FROM session_agent_runs JOIN tree ON parent_session_id=tree.id
) UPDATE session_agent_watches SET wake_suppressed=1, updated_at=CURRENT_TIMESTAMP WHERE parent_session_id IN tree AND state='pending'`, parent)
	return err
}

func ValidateTx(ctx context.Context, tx *sql.Tx, sessionID string, offered []OfferedEvent, claims []AgentWatchClaim, errOwned error) error {
	if len(claims) == 0 {
		return nil
	}
	if len(offered) == 0 {
		return fmt.Errorf("%w: agent watch wake without events", errOwned)
	}
	offeredKeys := make(map[string]OfferedEvent, len(offered))
	for _, event := range offered {
		offeredKeys[runKey(event.ID, event.Generation)] = event
	}
	for _, claim := range claims {
		if claim.WatchID == "" {
			return fmt.Errorf("%w: empty agent watch claim", errOwned)
		}
		var mode string
		var failFast bool
		var state string
		var suppressed bool
		err := tx.QueryRowContext(ctx, `SELECT mode,fail_fast,state,wake_suppressed FROM session_agent_watches WHERE watch_id=? AND parent_session_id=?`, claim.WatchID, sessionID).Scan(&mode, &failFast, &state, &suppressed)
		if errors.Is(err, sql.ErrNoRows) || state != AgentWatchStatePending || suppressed {
			return fmt.Errorf("%w: agent watch %s is not pending", errOwned, claim.WatchID)
		}
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `SELECT child_session_id,run_generation,position FROM session_agent_watch_targets WHERE watch_id=? ORDER BY position, child_session_id`, claim.WatchID)
		if err != nil {
			return err
		}
		var targets []AgentWatchTarget
		for rows.Next() {
			var target AgentWatchTarget
			if err := rows.Scan(&target.ChildSessionID, &target.RunGeneration, &target.Position); err != nil {
				rows.Close()
				return err
			}
			targets = append(targets, target)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(targets) == 0 {
			return fmt.Errorf("%w: agent watch %s has no targets", errOwned, claim.WatchID)
		}
		resolvedCount, candidateCount, nonSuccess := 0, 0, false
		for _, target := range targets {
			var rowParent, status, stopReason string
			var generation int64
			var collected, notified sql.NullTime
			var wakeSuppressed bool
			err := tx.QueryRowContext(ctx, `SELECT parent_session_id,run_generation,run_status,stop_reason,collected_at,notified_at,wake_suppressed FROM session_agent_runs WHERE child_session_id=?`, target.ChildSessionID).Scan(&rowParent, &generation, &status, &stopReason, &collected, &notified, &wakeSuppressed)
			if errors.Is(err, sql.ErrNoRows) {
				resolvedCount++
				continue
			}
			if err != nil {
				return err
			}
			if rowParent != sessionID || generation < target.RunGeneration {
				resolvedCount++
				continue
			}
			if generation > target.RunGeneration {
				return fmt.Errorf("%w: agent watch %s target %s advanced generation", errOwned, claim.WatchID, target.ChildSessionID)
			}
			recovered := false
			if !terminalStatus(status) {
				if event, ok := offeredKeys[runKey(target.ChildSessionID, target.RunGeneration)]; ok && event.Status == "interrupted" && event.StopReason == "host_restarted" {
					status, stopReason, recovered = "interrupted", "host_restarted", true
				} else {
					continue
				}
			}
			resolvedCount++
			if status != "completed" {
				nonSuccess = true
			}
			if !collected.Valid && !notified.Valid && !wakeSuppressed && stopReason != "parent_stopped" {
				if _, ok := offeredKeys[runKey(target.ChildSessionID, target.RunGeneration)]; !ok {
					return fmt.Errorf("%w: agent watch %s event %s was not offered", errOwned, claim.WatchID, target.ChildSessionID)
				}
				if recovered {
					// The recovery event is already eligible by generic validation.
				}
				candidateCount++
			}
		}
		satisfied := resolvedCount == len(targets)
		if mode == AgentWatchModeAny {
			satisfied = resolvedCount > 0
		} else if failFast && nonSuccess {
			satisfied = true
		}
		if !satisfied || candidateCount == 0 {
			return fmt.Errorf("%w: agent watch %s was invalidated before admission", errOwned, claim.WatchID)
		}
	}
	return nil
}

func runKey(id string, generation int64) string {
	return fmt.Sprintf("%s\x00%d", id, generation)
}

func terminalStatus(status string) bool {
	switch status {
	case "completed", "turn_limit", "cancelled", "interrupted", "failed":
		return true
	}
	return false
}

func MarkNotifiedTx(ctx context.Context, tx *sql.Tx, sessionID string, claims []AgentWatchClaim, at time.Time) error {
	for _, claim := range claims {
		if claim.WatchID == "" {
			continue
		}
		if _, err := tx.ExecContext(ctx, markAgentWatchNotifiedSQL, at, at, claim.WatchID, sessionID); err != nil {
			return fmt.Errorf("acknowledge agent watch %s: %w", claim.WatchID, err)
		}
	}
	return nil
}

// WakeAdmission fences one host lifecycle wake against collection, stop, and new generations.
type WakeAdmission struct {
	SessionID    string
	AgentEvents  []OfferedEvent
	AgentBarrier bool
	AgentWatches []AgentWatchClaim
}

// ValidateWakeAdmissionTx checks the wake under the admission transaction.
func ValidateWakeAdmissionTx(ctx context.Context, tx *sql.Tx, admission WakeAdmission, errOwned error) error {
	if len(admission.AgentEvents) == 0 {
		if admission.AgentBarrier {
			return fmt.Errorf("%w: empty agent barrier", errOwned)
		}
		if len(admission.AgentWatches) > 0 {
			return fmt.Errorf("%w: agent watch wake without events", errOwned)
		}
		return nil
	}
	var exists int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id=? AND archived=0`, admission.SessionID).Scan(&exists); err != nil {
		return err
	}
	if exists != 1 {
		return fmt.Errorf("%w: agent wake parent disappeared", errOwned)
	}
	if admission.AgentBarrier {
		rows, err := tx.QueryContext(ctx, `SELECT child_session_id,run_generation FROM session_agent_runs WHERE parent_session_id=? AND run_status IN ('queued','running','awaiting_approval')`, admission.SessionID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			var generation int64
			if err := rows.Scan(&id, &generation); err != nil {
				return err
			}
			// The host may prove a former owner dead without rewriting its row.
			// Only an offered restart event for this exact generation permits it.
			recovered := false
			for _, event := range admission.AgentEvents {
				if event.ID == id && event.Generation == generation && event.Status == "interrupted" && event.StopReason == "host_restarted" {
					recovered = true
					break
				}
			}
			if !recovered {
				return fmt.Errorf("%w: agent barrier has outstanding child %s", errOwned, id)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
	}
	for _, event := range admission.AgentEvents {
		var eligible int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_agent_runs WHERE child_session_id=? AND parent_session_id=? AND run_generation=? AND notified_at IS NULL AND collected_at IS NULL AND wake_suppressed=0 AND stop_reason!='parent_stopped' AND (run_status IN ('completed','turn_limit','cancelled','interrupted','failed') OR (?='interrupted' AND ?='host_restarted'))`, event.ID, admission.SessionID, event.Generation, event.Status, event.StopReason).Scan(&eligible)
		if err != nil {
			return err
		}
		if eligible != 1 {
			return fmt.Errorf("%w: agent event %s was invalidated before admission", errOwned, event.ID)
		}
	}
	return ValidateTx(ctx, tx, admission.SessionID, admission.AgentEvents, admission.AgentWatches, errOwned)
}
