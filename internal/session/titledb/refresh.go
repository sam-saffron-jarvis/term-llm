// Package titledb owns conditional refreshes of generated session titles.
package titledb

import (
	"context"
	"database/sql"
	"time"
)

// The attention marker is retained after marking a response seen. A new run
// can start before it appends any messages, hence the separate running check.
const titleRefreshGuard = `id = ? AND origin = 'web' AND mode = 'chat' AND NOT archived
	AND COALESCE(parent_id, '') = '' AND COALESCE(name, '') = '' AND title_source = 'generated'
	AND COALESCE(agent, '') = ? AND COALESCE(project_id, '') = ?
	AND title_basis_msg_seq = ? AND COALESCE(generated_short_title, '') = ? AND COALESCE(generated_long_title, '') = ?
	AND EXISTS (SELECT 1 FROM session_attention WHERE session_id = sessions.id
		AND outcome = 'completed' AND response_id = ? AND final_rev = sessions.transcript_rev)
	AND NOT EXISTS (SELECT 1 FROM serve_response_lifecycle WHERE session_id = sessions.id AND state = 'running')`

// Excerpt selects prompts separately from the answer so a tool-heavy reply
// cannot push recent requests out. Both arguments are internal SQL fragments.
func Excerpt(columns, userPredicate string) string {
	return `WITH eligible AS (SELECT id FROM sessions WHERE ` + titleRefreshGuard + `),
		prompts AS (SELECT * FROM messages WHERE session_id = (SELECT id FROM eligible)
			AND sequence > ? AND ` + userPredicate + ` ORDER BY sequence DESC LIMIT 8),
		answer AS (SELECT * FROM messages WHERE session_id = (SELECT id FROM eligible)
			AND sequence > ? AND role = 'assistant' AND NOT compaction_tail AND text_content <> ''
			ORDER BY sequence DESC LIMIT 1)
		SELECT ` + columns + ` FROM (SELECT * FROM prompts UNION ALL SELECT * FROM answer) ORDER BY sequence DESC`
}

// Save changes only title metadata: don't reorder Recent or touch the transcript.
func Save(ctx context.Context, db *sql.DB, guard []any, short, long string, basis int) (bool, error) {
	args := append([]any{short, long, time.Now().UTC(), basis}, guard...)
	result, err := db.ExecContext(ctx, `UPDATE sessions SET generated_short_title = ?, generated_long_title = ?,
		title_generated_at = ?, title_basis_msg_seq = ? WHERE `+titleRefreshGuard, args...)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
