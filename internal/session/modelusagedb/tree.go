package modelusagedb

import (
	"context"
	"database/sql"
	"fmt"
)

// TreeSession is one session of a delegation tree with its recorded usage.
// Total holds the session row's own counters, which can exceed Usage for work
// recorded before attribution existed.
type TreeSession struct {
	ID, ParentID    string
	Agent, Title    string
	Provider, Model string
	Total           Usage
	Usage           []Usage
}

// Tree loads a session and everything it delegated, at any depth and including
// archived sessions. Branches and side chats are not delegated work and have no
// parent_id. It is one statement, so every count is from the same moment, and
// UNION stops a corrupt parent cycle.
func Tree(ctx context.Context, db *sql.DB, readOnly bool, rootID string, details bool) ([]TreeSession, error) {
	// Headline totals don't need to fetch potentially large session summaries.
	labels := `'', ''`
	if details {
		labels = `COALESCE(s.agent, ''), COALESCE(NULLIF(s.name, ''), NULLIF(s.generated_short_title, ''), s.summary, '')`
	}
	rows, err := db.QueryContext(ctx, `
WITH RECURSIVE tree(id) AS (
	SELECT id FROM sessions WHERE id = ?1
	UNION
	SELECT s.id FROM tree JOIN sessions s ON s.parent_id = tree.id
)
SELECT s.id, COALESCE(s.parent_id, ''), `+labels+`,
       COALESCE(s.provider, ''), COALESCE(s.model, ''),
       COALESCE(s.input_tokens, 0), COALESCE(s.output_tokens, 0), COALESCE(s.cached_input_tokens, 0), COALESCE(s.cache_write_tokens, 0),
       u.session_id IS NOT NULL, `+selectColumns(db, readOnly)+`
FROM tree JOIN sessions s ON s.id = tree.id
LEFT JOIN session_model_usage u ON u.session_id = s.id
ORDER BY s.created_at, s.id`, rootID)
	if err != nil {
		return nil, fmt.Errorf("list usage tree: %w", err)
	}
	defer rows.Close()
	var out []TreeSession
	for rows.Next() {
		var node TreeSession
		var entry Usage
		var recorded bool
		targets := append([]any{&node.ID, &node.ParentID, &node.Agent, &node.Title, &node.Provider, &node.Model,
			&node.Total.InputTokens, &node.Total.OutputTokens, &node.Total.CachedInputTokens, &node.Total.CacheWriteTokens, &recorded},
			entry.scanTargets()...)
		if err := rows.Scan(targets...); err != nil {
			return nil, fmt.Errorf("scan usage tree: %w", err)
		}
		if len(out) == 0 || out[len(out)-1].ID != node.ID {
			out = append(out, node)
		}
		if recorded {
			out[len(out)-1].Usage = append(out[len(out)-1].Usage, entry)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read usage tree: %w", err)
	}
	return out, nil
}

// Ancestors returns the sessions a session was delegated from, nearest first.
func Ancestors(ctx context.Context, db *sql.DB, sessionID string) ([]string, error) {
	rows, err := db.QueryContext(ctx, `
WITH RECURSIVE up(id) AS (
	SELECT parent_id FROM sessions WHERE id = ?1 AND parent_id IS NOT NULL
	UNION
	SELECT s.parent_id FROM up JOIN sessions s ON s.id = up.id WHERE s.parent_id IS NOT NULL
)
SELECT id FROM up`, sessionID)
	if err != nil {
		return nil, fmt.Errorf("list session ancestors: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan session ancestor: %w", err)
		}
		out = append(out, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read session ancestors: %w", err)
	}
	return out, nil
}
