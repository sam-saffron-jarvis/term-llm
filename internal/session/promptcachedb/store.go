// Package promptcachedb owns each session's prompt cache lifetime setting and the request times that drive its automatic mode.
package promptcachedb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/session/modelusagedb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// SchemaV83 stores the setting apart from the sessions row, because every model
// request updates it. An empty mode follows the configured default. paused is
// set once a request came longer than ShortLifetime after the previous one.
const SchemaV83 = `
CREATE TABLE IF NOT EXISTS session_prompt_cache (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 mode TEXT NOT NULL DEFAULT '',
 paused INTEGER NOT NULL DEFAULT 0,
 last_request_ms INTEGER NOT NULL DEFAULT 0
);`

// FreshV83 is everything v83 adds to a new database.
const FreshV83 = SchemaV83 + modelusagedb.AddOneHourColumnV83

// ShortLifetime is how long a provider's default prompt cache survives unused.
const ShortLifetime = 5 * time.Minute

// MigrateV83 adds the settings table and the one-hour cache write counter.
func MigrateV83(db sqliteutil.Executor) error {
	if _, err := db.Exec(SchemaV83); err != nil {
		return fmt.Errorf("create session_prompt_cache: %w", err)
	}
	return modelusagedb.MigrateV83(db)
}

// State is one session's stored cache setting. The zero value is a session
// that never changed the setting or sent a request that supports it.
type State struct {
	Mode        string
	Paused      bool
	LastRequest time.Time
}

// Store reads and writes the setting. A nil Store means there is no writable
// session storage.
type Store struct{ db *sql.DB }

// New returns a Store over a writable session database.
func New(db *sql.DB) *Store { return &Store{db: db} }

// ErrUnavailable reports missing session storage.
var ErrUnavailable = errors.New("session storage is unavailable")

func scanState(row *sql.Row) (State, error) {
	var state State
	var lastMS int64
	if err := row.Scan(&state.Mode, &state.Paused, &lastMS); err != nil {
		return State{}, err
	}
	if lastMS > 0 {
		state.LastRequest = time.UnixMilli(lastMS)
	}
	return state, nil
}

// Load returns the state of a session, or the zero state if none is stored.
func (s *Store) Load(ctx context.Context, sessionID string) (State, error) {
	if s == nil {
		return State{}, ErrUnavailable
	}
	state, err := scanState(s.db.QueryRowContext(ctx, `SELECT mode, paused, last_request_ms FROM session_prompt_cache WHERE session_id = ?`, sessionID))
	if errors.Is(err, sql.ErrNoRows) {
		return State{}, nil
	}
	if err != nil {
		return State{}, fmt.Errorf("load prompt cache setting: %w", err)
	}
	return state, nil
}

// SetMode stores the setting and whether earlier pauses still count. A missing
// session returns sql.ErrNoRows.
func (s *Store) SetMode(ctx context.Context, sessionID, mode string, paused bool) error {
	if s == nil {
		return ErrUnavailable
	}
	result, err := s.db.ExecContext(ctx, `INSERT INTO session_prompt_cache (session_id, mode, paused)
 SELECT id, ?, ? FROM sessions WHERE id = ?
 ON CONFLICT (session_id) DO UPDATE SET mode = excluded.mode, paused = excluded.paused`, mode, paused, sessionID)
	if err != nil {
		return fmt.Errorf("save prompt cache setting: %w", err)
	}
	if rows, err := result.RowsAffected(); err != nil {
		return fmt.Errorf("count saved prompt cache settings: %w", err)
	} else if rows == 0 {
		return fmt.Errorf("save prompt cache setting: %w", sql.ErrNoRows)
	}
	return nil
}

// RecordRequest notes a request starting at now and returns the state to send
// it with. The cache lifetime runs from the start of the previous request.
func (s *Store) RecordRequest(ctx context.Context, sessionID string, now time.Time) (State, error) {
	if s == nil {
		return State{}, ErrUnavailable
	}
	state, err := scanState(s.db.QueryRowContext(ctx, `INSERT INTO session_prompt_cache (session_id, last_request_ms)
 SELECT id, ? FROM sessions WHERE id = ?
 ON CONFLICT (session_id) DO UPDATE SET
  paused = paused OR (last_request_ms > 0 AND excluded.last_request_ms - last_request_ms > ?),
  last_request_ms = excluded.last_request_ms
 RETURNING mode, paused, last_request_ms`, now.UnixMilli(), sessionID, ShortLifetime.Milliseconds()))
	if err != nil {
		return State{}, fmt.Errorf("record prompt cache request: %w", err)
	}
	return state, nil
}

// RecordUse notes that the cache was read at the given time by a request that
// isn't part of the chat. It never counts as a pause.
func (s *Store) RecordUse(ctx context.Context, sessionID string, at time.Time) error {
	if s == nil {
		return ErrUnavailable
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE session_prompt_cache SET last_request_ms = ?1 WHERE session_id = ?2 AND last_request_ms < ?1`, at.UnixMilli(), sessionID); err != nil {
		return fmt.Errorf("record prompt cache use: %w", err)
	}
	return nil
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// Inherit copies the source's state into a new branch, which starts from the
// same cached prefix.
func Inherit(ctx context.Context, q execer, branchID, sourceID string) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO session_prompt_cache (session_id, mode, paused, last_request_ms)
 SELECT ?, mode, paused, last_request_ms FROM session_prompt_cache WHERE session_id = ?`, branchID, sourceID); err != nil {
		return fmt.Errorf("inherit branch prompt cache setting: %w", err)
	}
	return nil
}
