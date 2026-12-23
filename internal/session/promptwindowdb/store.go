package promptwindowdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// SchemaV85 persists the frozen application system prompt for a session's
// current context window, along with the agent and runtime directory it is
// bound to. Missing rows represent legacy sessions not yet initialized;
// 'invalidated' prevents legacy seeding from resurrecting an older system row
// after an explicit rebind, fresh reset, or reload; 'pinned' freezes exact
// prompt bytes including empty and whitespace-only strings.
const SchemaV85 = `
CREATE TABLE IF NOT EXISTS session_prompt_window (
 session_id TEXT PRIMARY KEY REFERENCES sessions(id) ON DELETE CASCADE,
 state TEXT NOT NULL CHECK (state IN ('pinned', 'invalidated')),
 prompt TEXT NOT NULL DEFAULT '',
 agent TEXT NOT NULL DEFAULT '',
 runtime_dir TEXT NOT NULL DEFAULT ''
);`

// MigrateV85 creates the durable prompt window table without historical backfill.
func MigrateV85(db sqliteutil.Executor) error {
	if _, err := db.Exec(SchemaV85); err != nil {
		return fmt.Errorf("create session_prompt_window: %w", err)
	}
	return nil
}

// State distinguishes uninitialized legacy sessions, explicitly invalidated
// windows, and pinned prompt snapshots.
type State string

const (
	StateNone        State = ""
	StatePinned      State = "pinned"
	StateInvalidated State = "invalidated"
)

// Binding identifies the agent and canonical runtime directory a prompt window
// belongs to.
type Binding struct {
	Agent      string
	RuntimeDir string
}

// NormalizeBinding canonicalizes agent and runtime directory spelling.
func NormalizeBinding(agent, runtimeDir string) Binding {
	dir := strings.TrimSpace(runtimeDir)
	if dir != "" {
		dir = filepath.Clean(dir)
	}
	return Binding{Agent: strings.TrimSpace(agent), RuntimeDir: dir}
}

// Window is the durable prompt-window record for a single session.
type Window struct {
	State      State
	Prompt     string
	Agent      string
	RuntimeDir string
}

// Binding returns the normalized binding recorded on the window.
func (w Window) Binding() Binding {
	return NormalizeBinding(w.Agent, w.RuntimeDir)
}

// Matches reports whether w is pinned for the exact normalized binding.
func (w Window) Matches(binding Binding) bool {
	return w.State == StatePinned && w.Binding() == NormalizeBinding(binding.Agent, binding.RuntimeDir)
}

// RefreshCommit configures atomic prompt-window persistence inside
// RefreshSessionInputs.
type RefreshCommit struct {
	Binding Binding
	Force   bool
}

type refreshCommitKey struct{}

// WithRefreshCommit attaches prompt-window CAS/pin parameters to a
// RefreshSessionInputs context.
func WithRefreshCommit(ctx context.Context, binding Binding, force bool) context.Context {
	return context.WithValue(ctx, refreshCommitKey{}, RefreshCommit{
		Binding: NormalizeBinding(binding.Agent, binding.RuntimeDir),
		Force:   force,
	})
}

// RefreshCommitFromContext extracts prompt-window refresh parameters, if set.
func RefreshCommitFromContext(ctx context.Context) (RefreshCommit, bool) {
	if ctx == nil {
		return RefreshCommit{}, false
	}
	v, ok := ctx.Value(refreshCommitKey{}).(RefreshCommit)
	return v, ok
}

// CompactionPin carries the new pinned prompt to commit transactionally with a
// compaction boundary.
type CompactionPin struct {
	Prompt  string
	Binding Binding
}

type compactionPinKey struct{}

// WithCompactionPin attaches a prompt-window update to commit inside the same
// SQLite transaction as a compaction boundary advance.
func WithCompactionPin(ctx context.Context, prompt string, binding Binding) context.Context {
	return context.WithValue(ctx, compactionPinKey{}, CompactionPin{
		Prompt:  prompt,
		Binding: NormalizeBinding(binding.Agent, binding.RuntimeDir),
	})
}

// CompactionPinFromContext extracts a compaction prompt-window update, if set.
func CompactionPinFromContext(ctx context.Context) (CompactionPin, bool) {
	if ctx == nil {
		return CompactionPin{}, false
	}
	v, ok := ctx.Value(compactionPinKey{}).(CompactionPin)
	return v, ok
}

type queryExecer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

type rowQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

type execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

// LoadTx loads the prompt-window record for sessionID, returning StateNone when
// no row exists.
func LoadTx(ctx context.Context, q rowQuerier, sessionID string) (Window, error) {
	var w Window
	var state string
	err := q.QueryRowContext(ctx,
		`SELECT state, prompt, agent, runtime_dir FROM session_prompt_window WHERE session_id = ?`,
		sessionID,
	).Scan(&state, &w.Prompt, &w.Agent, &w.RuntimeDir)
	if errors.Is(err, sql.ErrNoRows) {
		return Window{State: StateNone}, nil
	}
	if err != nil {
		return Window{}, fmt.Errorf("load prompt window: %w", err)
	}
	w.State = State(state)
	return w, nil
}

// PinTx atomically records a pinned prompt snapshot and binding for an existing
// session. Returns sql.ErrNoRows if sessionID does not exist.
func PinTx(ctx context.Context, q execer, sessionID, prompt string, binding Binding) error {
	binding = NormalizeBinding(binding.Agent, binding.RuntimeDir)
	result, err := q.ExecContext(ctx, `INSERT INTO session_prompt_window (session_id, state, prompt, agent, runtime_dir)
 SELECT id, 'pinned', ?, ?, ? FROM sessions WHERE id = ?
 ON CONFLICT (session_id) DO UPDATE SET
  state = 'pinned',
  prompt = excluded.prompt,
  agent = excluded.agent,
  runtime_dir = excluded.runtime_dir`,
		prompt, binding.Agent, binding.RuntimeDir, sessionID,
	)
	if err != nil {
		return fmt.Errorf("pin prompt window: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count pinned prompt window: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("pin prompt window: %w", sql.ErrNoRows)
	}
	return nil
}

// InvalidateTx marks an existing session's prompt window as invalidated so
// subsequent resumes will re-render rather than resurrecting an older system
// row. Returns sql.ErrNoRows if sessionID does not exist.
func InvalidateTx(ctx context.Context, q execer, sessionID string) error {
	result, err := q.ExecContext(ctx, `INSERT INTO session_prompt_window (session_id, state, prompt, agent, runtime_dir)
 SELECT id, 'invalidated', '', '', '' FROM sessions WHERE id = ?
 ON CONFLICT (session_id) DO UPDATE SET
  state = 'invalidated',
  prompt = '',
  agent = '',
  runtime_dir = ''`,
		sessionID,
	)
	if err != nil {
		return fmt.Errorf("invalidate prompt window: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("count invalidated prompt window: %w", err)
	}
	if rows == 0 {
		return fmt.Errorf("invalidate prompt window: %w", sql.ErrNoRows)
	}
	return nil
}

// InheritTx copies the source session's prompt-window row into a new branch in
// the same transaction.
func InheritTx(ctx context.Context, q execer, branchID, sourceID string) error {
	if _, err := q.ExecContext(ctx, `INSERT INTO session_prompt_window (session_id, state, prompt, agent, runtime_dir)
 SELECT ?, state, prompt, agent, runtime_dir FROM session_prompt_window WHERE session_id = ?`,
		branchID, sourceID,
	); err != nil {
		return fmt.Errorf("inherit branch prompt window: %w", err)
	}
	return nil
}

// CommitCASTx writes a pinned prompt snapshot inside an active transaction.
// When force is false and a pinned row already matches binding, the existing
// committed row is returned unchanged without overwriting it.
func CommitCASTx(ctx context.Context, q queryExecer, sessionID, prompt string, binding Binding, force bool) (Window, bool, error) {
	binding = NormalizeBinding(binding.Agent, binding.RuntimeDir)
	existing, err := LoadTx(ctx, q, sessionID)
	if err != nil {
		return Window{}, false, err
	}
	if !force && existing.Matches(binding) {
		return existing, false, nil
	}
	if err := PinTx(ctx, q, sessionID, prompt, binding); err != nil {
		return Window{}, false, err
	}
	var changed bool
	switch existing.State {
	case StatePinned:
		changed = existing.Prompt != prompt || !existing.Matches(binding)
	case StateInvalidated:
		changed = true
	default:
		changed = force || prompt != ""
	}
	return Window{
		State:      StatePinned,
		Prompt:     prompt,
		Agent:      binding.Agent,
		RuntimeDir: binding.RuntimeDir,
	}, changed, nil
}

// FindLegacyLeadingSystemTx inspects a legacy session's messages (without a
// prompt-window row) for a saved leading system message. It checks the active
// compaction boundary start first when valid, falling back to sequence 0 for
// compacted histories where ApplyCompaction stripped the leading system row.
func FindLegacyLeadingSystemTx(ctx context.Context, q rowQuerier, sessionID string, hasCompactionSeq, hasCompactionCount bool) (string, bool, error) {
	compSeq, compCount := -1, 0
	var err error
	switch {
	case hasCompactionSeq && hasCompactionCount:
		err = q.QueryRowContext(ctx, `SELECT COALESCE(compaction_seq, -1), COALESCE(compaction_count, 0) FROM sessions WHERE id = ?`, sessionID).Scan(&compSeq, &compCount)
	case hasCompactionSeq:
		err = q.QueryRowContext(ctx, `SELECT COALESCE(compaction_seq, -1) FROM sessions WHERE id = ?`, sessionID).Scan(&compSeq)
	default:
		var exists int
		err = q.QueryRowContext(ctx, `SELECT 1 FROM sessions WHERE id = ?`, sessionID).Scan(&exists)
	}
	if err != nil {
		return "", false, err
	}
	if compSeq > 0 || (compSeq == 0 && compCount > 0) {
		var role, text string
		err := q.QueryRowContext(ctx,
			`SELECT role, COALESCE(text_content, '') FROM messages WHERE session_id = ? AND sequence >= ? ORDER BY sequence, id LIMIT 1`,
			sessionID, compSeq,
		).Scan(&role, &text)
		if err == nil && role == "system" {
			return text, true, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", false, fmt.Errorf("read legacy compacted leading system: %w", err)
		}
	}
	var role, text string
	err = q.QueryRowContext(ctx,
		`SELECT role, COALESCE(text_content, '') FROM messages WHERE session_id = ? ORDER BY sequence, id LIMIT 1`,
		sessionID,
	).Scan(&role, &text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("read legacy leading system: %w", err)
	}
	if role != "system" {
		return "", false, nil
	}
	return text, true, nil
}

// SeedLegacyTx loads an existing prompt-window row or, if absent, seeds it
// once from the session's saved leading system message via CAS.
func SeedLegacyTx(ctx context.Context, q queryExecer, sessionID string, binding Binding, hasCompactionSeq, hasCompactionCount bool) (Window, bool, error) {
	binding = NormalizeBinding(binding.Agent, binding.RuntimeDir)
	existing, err := LoadTx(ctx, q, sessionID)
	if err != nil {
		return Window{}, false, err
	}
	if existing.State != StateNone {
		return existing, existing.Matches(binding), nil
	}
	legacyPrompt, found, err := FindLegacyLeadingSystemTx(ctx, q, sessionID, hasCompactionSeq, hasCompactionCount)
	if err != nil {
		return Window{}, false, err
	}
	if !found {
		return Window{State: StateNone}, false, nil
	}
	if _, err := q.ExecContext(ctx, `INSERT INTO session_prompt_window (session_id, state, prompt, agent, runtime_dir)
 VALUES (?, 'pinned', ?, ?, ?)
 ON CONFLICT (session_id) DO NOTHING`,
		sessionID, legacyPrompt, binding.Agent, binding.RuntimeDir,
	); err != nil {
		return Window{}, false, fmt.Errorf("seed legacy prompt window: %w", err)
	}
	committed, err := LoadTx(ctx, q, sessionID)
	if err != nil {
		return Window{}, false, err
	}
	return committed, committed.Matches(binding), nil
}
