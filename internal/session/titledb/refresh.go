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

// Excerpt finds the last text reply between successive prompts, regardless of
// how many tool calls or interim assistant messages precede it. Window only the
// bounded prompt IDs, not the entire transcript. Include pre-basis context for
// the inactivity check and for callers requesting more history than cadence.
func Excerpt(columns, userPredicate string) string {
	return `WITH eligible AS (SELECT id FROM sessions WHERE ` + titleRefreshGuard + `
		AND EXISTS (SELECT 1 FROM messages WHERE session_id = sessions.id
			AND sequence > sessions.title_basis_msg_seq AND role = 'user')),
	prompts AS (SELECT id, session_id, sequence FROM messages
		WHERE session_id = (SELECT id FROM eligible) AND ` + userPredicate + `
		ORDER BY sequence DESC LIMIT ?),
	bounds AS (SELECT *, lag(sequence, 1, 9223372036854775807) OVER (ORDER BY sequence DESC) AS stop FROM prompts)
	SELECT ` + columns + ` FROM messages WHERE id IN (
		SELECT id FROM prompts UNION ALL
		SELECT (SELECT m.id FROM messages m WHERE m.session_id = b.session_id
			AND m.sequence > b.sequence AND m.sequence < b.stop
			AND m.role = 'assistant' AND NOT m.compaction_tail AND m.text_content <> ''
			ORDER BY m.sequence DESC LIMIT 1) FROM bounds b
	) ORDER BY sequence DESC`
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
