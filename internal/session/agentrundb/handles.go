package agentrundb

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

// HandleAlphabet is lowercase Crockford base32. Handles are a fixed "a" plus
// four uniformly random symbols, so they never collide with generated session
// IDs (which start with a digit) and never derive from order, names or labels.
const HandleAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// HandleCandidates bounds retries after actual reservation collisions.
const HandleCandidates = 5

// SchemaV81 is the per-parent handle reservation table. A NULL child is an
// inherited exclusion copied into a branch; it reserves the spelling without
// granting any lookup. There is deliberately no foreign key: deleting a child
// must not release its handle while the parent exists.
const SchemaV81 = `
CREATE TABLE IF NOT EXISTS session_agent_handles (
 parent_session_id TEXT NOT NULL,
 handle TEXT NOT NULL,
 child_session_id TEXT UNIQUE,
 PRIMARY KEY(parent_session_id, handle)
);`

// InheritHandlesSQL reserves every issued or inherited source handle as an
// unbound exclusion in a new branch. Arguments: branch ID, source ID.
const InheritHandlesSQL = `INSERT OR IGNORE INTO session_agent_handles (parent_session_id,handle,child_session_id)
 SELECT ?,handle,NULL FROM session_agent_handles WHERE parent_session_id=?`

// handleColumn reads the immutable binding without duplicating it on runs.
const handleColumn = `,(SELECT h.handle FROM session_agent_handles h WHERE h.child_session_id=session_agent_runs.child_session_id AND h.parent_session_id=session_agent_runs.parent_session_id)`

// MigrateHandlesV81 creates the handle reservation table without backfill.
func MigrateHandlesV81(db sqliteutil.Executor) error {
	if _, err := db.Exec(SchemaV81); err != nil {
		return fmt.Errorf("create session_agent_handles: %w", err)
	}
	return nil
}

// ValidHandle reports whether s is exactly a host-minted handle spelling.
func ValidHandle(s string) bool {
	if len(s) != 5 || s[0] != 'a' {
		return false
	}
	for i := 1; i < len(s); i++ {
		if !validHandleSymbol(s[i]) {
			return false
		}
	}
	return true
}

func validHandleSymbol(c byte) bool {
	for i := 0; i < len(HandleAlphabet); i++ {
		if HandleAlphabet[i] == c {
			return true
		}
	}
	return false
}

// NewHandle draws one uniformly random candidate.
func NewHandle() (string, error) {
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", fmt.Errorf("generate agent handle: %w", err)
	}
	out := []byte{'a', 0, 0, 0, 0}
	for i, b := range raw {
		out[i+1] = HandleAlphabet[b&31] // 256 is a multiple of 32: uniform.
	}
	return string(out), nil
}

type execQuerier interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// CreateWithHandle inserts a new run and binds a handle in one transaction.
// It returns "" (with the run committed ID-only) when the parent session row is
// absent or every candidate collided. Any error rolls back both writes.
func CreateWithHandle(ctx context.Context, db *sql.DB, run Run, next func() (string, error)) (string, error) {
	if run.ID == "" || run.ParentSessionID == "" {
		return "", errors.New("agent handle requires a child and parent session")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("begin agent handle reservation: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := put(ctx, tx, run); err != nil {
		return "", err
	}
	handle, err := reserve(ctx, tx, run.ParentSessionID, run.ID, next)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("commit agent handle reservation: %w", err)
	}
	return handle, nil
}

func reserve(ctx context.Context, q execQuerier, parent, child string, next func() (string, error)) (string, error) {
	var exists int
	if err := q.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id=?`, parent).Scan(&exists); err != nil {
		return "", fmt.Errorf("check agent handle parent: %w", err)
	}
	if exists == 0 {
		return "", nil
	}
	for range HandleCandidates {
		candidate, err := next()
		if err != nil {
			return "", err
		}
		if !ValidHandle(candidate) {
			return "", fmt.Errorf("invalid agent handle candidate %q", candidate)
		}
		result, err := q.ExecContext(ctx, `INSERT INTO session_agent_handles (parent_session_id,handle,child_session_id) VALUES (?,?,?) ON CONFLICT(parent_session_id,handle) DO NOTHING`, parent, candidate, child)
		if err != nil {
			return "", fmt.Errorf("reserve agent handle: %w", err)
		}
		if rows, err := result.RowsAffected(); err != nil {
			return "", fmt.Errorf("reserve agent handle: %w", err)
		} else if rows == 1 {
			return candidate, nil
		}
	}
	return "", nil
}

// ResolveHandle returns the child bound to handle in parent's own namespace.
// Unbound exclusions and other parents' bindings are sql.ErrNoRows.
func ResolveHandle(ctx context.Context, db *sql.DB, parent, handle string) (string, error) {
	var child sql.NullString
	err := db.QueryRowContext(ctx, `SELECT child_session_id FROM session_agent_handles WHERE parent_session_id=? AND handle=?`, parent, handle).Scan(&child)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
		return "", fmt.Errorf("resolve agent handle: %w", err)
	}
	if !child.Valid || child.String == "" {
		return "", sql.ErrNoRows
	}
	return child.String, nil
}

// SetLabel records an applied assignment on one exact generation. Put keeps
// the label of an existing generation, so older snapshots cannot revert it.
func SetLabel(ctx context.Context, db *sql.DB, id string, generation int64, label string) error {
	if _, err := db.ExecContext(ctx, `UPDATE session_agent_runs SET label=? WHERE child_session_id=? AND run_generation=?`, label, id, generation); err != nil {
		return fmt.Errorf("save agent label: %w", err)
	}
	return nil
}
