package recall

import (
	"context"
	"database/sql"
	"errors"

	"github.com/term-llm/term-llm/internal/session/searchindex"
)

// Read-only equivalent of the store's active-context boundary check. A stale
// boundary must not advertise recovery or be repaired by this reader.
const boundarySQL = `CASE WHEN (s.compaction_seq > 0 OR (s.compaction_seq = 0 AND s.compaction_count > 0))
 AND EXISTS (SELECT 1 FROM messages WHERE session_id=s.id AND sequence >= s.compaction_seq)
 THEN s.compaction_seq ELSE -1 END`

const personalChat = `s.origin = 'web' AND s.mode = 'chat' AND s.parent_id IS NULL AND s.archived = FALSE AND s.share IS NULL AND s.agent = ?`

// Probe checks a bound session; personalChat is a narrowing filter for an
// explicitly trusted single-user host, never an author-based access check.
func Probe(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, a Access) (Capabilities, error) {
	var c Capabilities
	if a.SessionID == "" {
		return c, nil
	}
	var boundary int
	err := db.QueryRowContext(ctx, `SELECT `+boundarySQL+`, COALESCE((`+personalChat+`), FALSE) FROM sessions s WHERE s.id=? AND s.origin <> 'telegram'`, a.HistoryAgent, a.SessionID).Scan(&boundary, &c.History)
	if errors.Is(err, sql.ErrNoRows) {
		return c, nil
	}
	if err != nil {
		return Capabilities{}, err
	}
	c.Current = boundary >= 0
	c.History = c.History && a.HistoryAgent != ""
	return c, nil
}

// sessionFilter applies identically to discovery, cursors and direct reads.
func sessionFilter(a Access, caps Capabilities, history bool, id string) (string, []any) {
	if !history && caps.Current && (id == "" || id == a.SessionID) {
		return `s.id = ?`, []any{a.SessionID}
	}
	if !history || !caps.History || a.HistoryAgent == "" {
		return `0`, nil
	}
	filter := personalChat + ` AND s.id <> ?`
	args := []any{a.HistoryAgent, a.SessionID}
	if id != "" {
		filter += ` AND s.id = ?`
		args = append(args, id)
	}
	return filter, args
}

func target(ctx context.Context, tx *sql.Tx, a Access, caps Capabilities, history bool, id string) (int, bool, error) {
	if history && id == "" {
		return -1, false, nil
	}
	filter, args := sessionFilter(a, caps, history, id)
	var seq int
	err := tx.QueryRowContext(ctx, `SELECT `+boundarySQL+` FROM sessions s WHERE `+filter, args...).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, false, nil
	}
	return seq, err == nil, err
}

func visibleSQL() string { return searchindex.VisibleSQL("m", true, true) }
