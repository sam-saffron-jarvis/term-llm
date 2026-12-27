// Package spilldb owns durable per-session automatic spill counters.
package spilldb

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// SchemaV87 stores the highest reserved automatic spill number per session.
const SchemaV87 = `
CREATE TABLE IF NOT EXISTS session_spill_counters (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 last_reserved INTEGER NOT NULL DEFAULT 0 CHECK (last_reserved >= 0)
);`

// MigrateV87 introduces durable per-session spill counters without historical backfill.
func MigrateV87(db sqliteutil.Executor) error {
	if _, err := db.Exec(SchemaV87); err != nil {
		return fmt.Errorf("create session_spill_counters: %w", err)
	}
	return nil
}

// Reserve atomically advances and returns the next positive spill number for
// sessionID. Returns sql.ErrNoRows when the session row does not exist.
func Reserve(ctx context.Context, db *sql.DB, sessionID string) (int64, error) {
	var reserved int64
	err := db.QueryRowContext(ctx, `INSERT INTO session_spill_counters (session_id, last_reserved)
 SELECT id, 1 FROM sessions WHERE id = ?
 ON CONFLICT (session_id) DO UPDATE SET last_reserved = session_spill_counters.last_reserved + 1
 RETURNING last_reserved`, sessionID).Scan(&reserved)
	if err != nil {
		return 0, err
	}
	return reserved, nil
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Inherit copies the source session's highest reserved spill number into a new
// branch within the same branch creation transaction.
func Inherit(ctx context.Context, q execer, branchID, sourceID string) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO session_spill_counters (session_id, last_reserved)
 SELECT ?, last_reserved FROM session_spill_counters WHERE session_id = ?`, branchID, sourceID); err != nil {
		return fmt.Errorf("inherit branch spill counter: %w", err)
	}
	return nil
}
