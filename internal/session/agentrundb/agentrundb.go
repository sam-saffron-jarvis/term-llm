package agentrundb

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// Run is the durable subagent execution record (aliased as session.AgentRun).
type Run struct {
	ID               string               `json:"agent_id"`
	ParentSessionID  string               `json:"parent_session_id"`
	ParentResponseID string               `json:"parent_response_id,omitempty"`
	AgentName        string               `json:"agent_name"`
	Label            string               `json:"label,omitempty"`
	Handle           string               `json:"handle,omitempty"` // Read-only projection of session_agent_handles
	Prompt           string               `json:"prompt"`
	Model            string               `json:"model,omitempty"`
	BaseDir          string               `json:"base_dir,omitempty"`
	RunGeneration    int64                `json:"run_generation"`
	NotifyWhenDone   bool                 `json:"notify_when_done,omitempty"`
	NotifyOrigin     string               `json:"notify_origin,omitempty"`
	WakeSuppressed   bool                 `json:"wake_suppressed,omitempty"`
	NotifiedAt       time.Time            `json:"notified_at,omitempty"`
	Started          bool                 `json:"started"`
	Status           string               `json:"status"`
	StopReason       string               `json:"stop_reason,omitempty"`
	CurrentTool      string               `json:"current_tool,omitempty"`
	ProviderActivity string               `json:"provider_activity,omitempty"` // Live only; not persisted.
	TurnsUsed        int                  `json:"turns_used"`
	TurnsGranted     int                  `json:"turns_granted"`
	Output           string               `json:"output,omitempty"`
	Media            []core.MediaArtifact `json:"-"`
	Error            string               `json:"error,omitempty"`
	OwnerInstanceID  string               `json:"owner_instance_id"`
	UpdatedAt        time.Time            `json:"last_activity"`
	CollectedAt      time.Time            `json:"collected_at,omitempty"`
}

const SchemaV62 = `
CREATE TABLE IF NOT EXISTS session_agent_runs (
 child_session_id TEXT PRIMARY KEY,
 parent_session_id TEXT NOT NULL,
 agent_name TEXT NOT NULL,
 prompt TEXT NOT NULL,
 model TEXT NOT NULL DEFAULT '',
 started INTEGER NOT NULL DEFAULT 1,
 run_status TEXT NOT NULL,
 stop_reason TEXT NOT NULL DEFAULT '',
 turns_used INTEGER NOT NULL DEFAULT 0,
 turns_granted INTEGER NOT NULL DEFAULT 500,
 output TEXT NOT NULL DEFAULT '',
 error TEXT NOT NULL DEFAULT '',
 owner_instance_id TEXT NOT NULL,
 updated_at DATETIME NOT NULL,
 collected_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_session_agent_runs_parent ON session_agent_runs(parent_session_id, updated_at);`

// SchemaV63 is the current released shape; v62 remains immutable for migration tests.
const SchemaV63 = `
CREATE TABLE IF NOT EXISTS session_agent_runs (
 child_session_id TEXT PRIMARY KEY,
 parent_session_id TEXT NOT NULL,
 agent_name TEXT NOT NULL,
 label TEXT NOT NULL DEFAULT '',
 prompt TEXT NOT NULL,
 model TEXT NOT NULL DEFAULT '',
 base_dir TEXT NOT NULL DEFAULT '',
 parent_response_id TEXT NOT NULL DEFAULT '',
 run_generation INTEGER NOT NULL DEFAULT 0,
 notify_when_done INTEGER NOT NULL DEFAULT 0,
 notify_origin TEXT NOT NULL DEFAULT '',
 media_json TEXT NOT NULL DEFAULT '[]',
 notified_at DATETIME,
 wake_suppressed INTEGER NOT NULL DEFAULT 0,
 started INTEGER NOT NULL DEFAULT 1,
 run_status TEXT NOT NULL,
 stop_reason TEXT NOT NULL DEFAULT '',
 turns_used INTEGER NOT NULL DEFAULT 0,
 turns_granted INTEGER NOT NULL DEFAULT 500,
 output TEXT NOT NULL DEFAULT '',
 error TEXT NOT NULL DEFAULT '',
 owner_instance_id TEXT NOT NULL,
 updated_at DATETIME NOT NULL,
 collected_at DATETIME
);
CREATE INDEX IF NOT EXISTS idx_session_agent_runs_parent ON session_agent_runs(parent_session_id, updated_at);
CREATE INDEX IF NOT EXISTS idx_session_agent_runs_pending ON session_agent_runs(parent_session_id, updated_at) WHERE notify_origin != '' AND notified_at IS NULL AND collected_at IS NULL AND wake_suppressed=0;`

const Columns = `child_session_id,parent_session_id,agent_name,label,prompt,model,base_dir,parent_response_id,run_generation,notify_when_done,notify_origin,media_json,notified_at,wake_suppressed,started,run_status,stop_reason,turns_used,turns_granted,output,error,owner_instance_id,updated_at,collected_at`

func Put(ctx context.Context, db *sql.DB, a Run) error { return put(ctx, db, a) }

// put never rewrites the label of an existing generation: an applied
// assignment goes through SetLabel, so a delayed snapshot cannot revert it.
func put(ctx context.Context, db execQuerier, a Run) error {
	var collected any
	if !a.CollectedAt.IsZero() {
		collected = a.CollectedAt
	}
	var notified any
	if !a.NotifiedAt.IsZero() {
		notified = a.NotifiedAt
	}
	media, err := json.Marshal(a.Media)
	if err != nil {
		return fmt.Errorf("encode agent media: %w", err)
	}
	_, err = db.ExecContext(ctx, `INSERT INTO session_agent_runs (child_session_id,parent_session_id,agent_name,label,prompt,model,base_dir,parent_response_id,run_generation,notify_when_done,notify_origin,media_json,notified_at,wake_suppressed,started,run_status,stop_reason,turns_used,turns_granted,output,error,owner_instance_id,updated_at,collected_at)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(child_session_id) DO UPDATE SET label=CASE WHEN excluded.run_generation!=session_agent_runs.run_generation THEN excluded.label ELSE session_agent_runs.label END,model=excluded.model,base_dir=excluded.base_dir,parent_response_id=excluded.parent_response_id,run_generation=excluded.run_generation,notify_when_done=excluded.notify_when_done,notify_origin=excluded.notify_origin,media_json=excluded.media_json,notified_at=CASE WHEN excluded.run_generation!=session_agent_runs.run_generation THEN excluded.notified_at ELSE COALESCE(excluded.notified_at,session_agent_runs.notified_at) END,started=excluded.started,run_status=excluded.run_status,stop_reason=excluded.stop_reason,wake_suppressed=CASE WHEN excluded.run_generation!=session_agent_runs.run_generation THEN excluded.wake_suppressed ELSE MAX(excluded.wake_suppressed,session_agent_runs.wake_suppressed) END,turns_used=excluded.turns_used,turns_granted=excluded.turns_granted,output=excluded.output,error=excluded.error,owner_instance_id=excluded.owner_instance_id,updated_at=excluded.updated_at,collected_at=CASE WHEN excluded.run_generation!=session_agent_runs.run_generation THEN excluded.collected_at ELSE COALESCE(excluded.collected_at,session_agent_runs.collected_at) END WHERE excluded.run_generation>=session_agent_runs.run_generation AND (excluded.run_generation!=session_agent_runs.run_generation OR session_agent_runs.run_status NOT IN ('completed','turn_limit','cancelled','interrupted','failed') OR excluded.run_status NOT IN ('queued','running','awaiting_approval'))`,
		a.ID, a.ParentSessionID, a.AgentName, a.Label, a.Prompt, a.Model, a.BaseDir, a.ParentResponseID, a.RunGeneration, a.NotifyWhenDone, a.NotifyOrigin, string(media), notified, a.WakeSuppressed, a.Started, a.Status, a.StopReason, a.TurnsUsed, a.TurnsGranted, a.Output, a.Error, a.OwnerInstanceID, a.UpdatedAt, collected)
	if err != nil {
		return fmt.Errorf("save agent run: %w", err)
	}
	return nil
}

// columns optionally appends the read-only handle projection.
func columns(handles bool) string {
	if handles {
		return Columns + handleColumn
	}
	return Columns
}

func scan(row interface{ Scan(...any) error }, handles bool) (Run, error) {
	var a Run
	var collected, notified sql.NullTime
	var media string
	var handle sql.NullString
	dest := []any{&a.ID, &a.ParentSessionID, &a.AgentName, &a.Label, &a.Prompt, &a.Model, &a.BaseDir, &a.ParentResponseID, &a.RunGeneration, &a.NotifyWhenDone, &a.NotifyOrigin, &media, &notified, &a.WakeSuppressed, &a.Started, &a.Status, &a.StopReason, &a.TurnsUsed, &a.TurnsGranted, &a.Output, &a.Error, &a.OwnerInstanceID, &a.UpdatedAt, &collected}
	if handles {
		dest = append(dest, &handle)
	}
	err := row.Scan(dest...)
	a.Handle = handle.String
	if err != nil {
		return a, err
	}
	if err := json.Unmarshal([]byte(media), &a.Media); err != nil {
		return a, fmt.Errorf("decode agent media: %w", err)
	}
	if notified.Valid {
		a.NotifiedAt = notified.Time
	}
	if collected.Valid {
		a.CollectedAt = collected.Time
	}
	return a, err
}

func Get(ctx context.Context, db *sql.DB, id string, handles bool) (Run, error) {
	a, err := scan(db.QueryRowContext(ctx, `SELECT `+columns(handles)+` FROM session_agent_runs WHERE child_session_id=?`, id), handles)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return a, fmt.Errorf("get agent run: %w", err)
	}
	return a, err
}

func List(ctx context.Context, db *sql.DB, parent string, handles bool) ([]Run, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+columns(handles)+` FROM session_agent_runs WHERE parent_session_id=? ORDER BY updated_at DESC`, parent)
	if err != nil {
		return nil, fmt.Errorf("list agent runs: %w", err)
	}
	defer rows.Close()
	var agents []Run
	for rows.Next() {
		a, err := scan(rows, handles)
		if err != nil {
			return nil, fmt.Errorf("scan agent run: %w", err)
		}
		agents = append(agents, a)
	}
	return agents, rows.Err()
}

func ListPending(ctx context.Context, db *sql.DB, parent string, handles bool) ([]Run, error) {
	query := `SELECT ` + columns(handles) + ` FROM session_agent_runs WHERE notified_at IS NULL AND collected_at IS NULL AND wake_suppressed=0 AND stop_reason != 'parent_stopped'`
	var args []any
	if parent != "" {
		query += " AND parent_session_id=?"
		args = append(args, parent)
	}
	rows, err := db.QueryContext(ctx, query+" ORDER BY updated_at", args...)
	if err != nil {
		return nil, fmt.Errorf("list pending agent completions: %w", err)
	}
	defer rows.Close()
	var runs []Run
	for rows.Next() {
		a, err := scan(rows, handles)
		if err != nil {
			return nil, err
		}
		runs = append(runs, a)
	}
	return runs, rows.Err()
}

func MarkNotified(ctx context.Context, db *sql.DB, id string, generation int64, at time.Time) (bool, error) {
	result, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET notified_at=? WHERE child_session_id=? AND run_generation=? AND notified_at IS NULL AND collected_at IS NULL`, at, id, generation)
	if err != nil {
		return false, fmt.Errorf("acknowledge agent completion: %w", err)
	}
	rows, err := result.RowsAffected()
	return rows > 0, err
}

func SuppressPending(ctx context.Context, db *sql.DB, parent string) error {
	_, err := db.ExecContext(ctx, `WITH RECURSIVE tree(id) AS (
 SELECT ? UNION SELECT child_session_id FROM session_agent_runs JOIN tree ON parent_session_id=tree.id
) UPDATE session_agent_runs SET wake_suppressed=1 WHERE parent_session_id IN tree AND notified_at IS NULL AND collected_at IS NULL`, parent)
	if err != nil {
		return fmt.Errorf("suppress stopped parent agent wakes: %w", err)
	}
	return nil
}

func Collect(ctx context.Context, db *sql.DB, id string, at time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET collected_at=COALESCE(collected_at,?) WHERE child_session_id=?`, at, id)
	if err != nil {
		return fmt.Errorf("collect agent run: %w", err)
	}
	return nil
}

func CollectGeneration(ctx context.Context, db *sql.DB, id string, generation int64, at time.Time) error {
	_, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET collected_at=COALESCE(collected_at,?) WHERE child_session_id=? AND run_generation=?`, at, id, generation)
	return err
}

func SuppressForTurn(ctx context.Context, db *sql.DB, parent, response string) error {
	if _, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET wake_suppressed=1 WHERE parent_session_id=? AND notified_at IS NULL AND collected_at IS NULL AND (parent_response_id=? OR run_status IN ('queued','running','awaiting_approval'))`, parent, response); err != nil {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE session_agent_watches SET wake_suppressed=1, updated_at=CURRENT_TIMESTAMP WHERE parent_session_id=? AND state='pending' AND (parent_response_id=? OR EXISTS (
 SELECT 1 FROM session_agent_watch_targets t JOIN session_agent_runs r ON r.child_session_id=t.child_session_id
 WHERE t.watch_id=session_agent_watches.watch_id AND r.parent_session_id=session_agent_watches.parent_session_id
 AND (r.parent_response_id=? OR r.run_status IN ('queued','running','awaiting_approval'))))`, parent, response, response)
	return err
}

func SuppressEvents(ctx context.Context, db *sql.DB, events []Run) error {
	for _, event := range events {
		if _, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET wake_suppressed=1 WHERE child_session_id=? AND parent_session_id=? AND run_generation=?`, event.ID, event.ParentSessionID, event.RunGeneration); err != nil {
			return err
		}
	}
	return nil
}

func MigrateLabelV79(db sqliteutil.Executor) error {
	exists, err := sqliteutil.ColumnExists(db, "session_agent_runs", "label")
	if err != nil {
		return fmt.Errorf("inspect session_agent_runs.label: %w", err)
	}
	if !exists {
		if _, err := db.Exec(`ALTER TABLE session_agent_runs ADD COLUMN label TEXT NOT NULL DEFAULT ''`); err != nil {
			return fmt.Errorf("add session_agent_runs.label: %w", err)
		}
	}
	return nil
}
