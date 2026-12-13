package compactiondb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ActiveStart returns the first sequence of the active context, or
// -1 when the whole transcript is active. It mirrors LoadActiveMessages: no
// boundary (HasCompactionBoundary's rule) or a stale one with no rows at or
// after it both mean the whole transcript, and the rewrite then clears it.
func ActiveStart(ctx context.Context, tx *sql.Tx, sessionID string, hasCount bool) (int, error) {
	query := "SELECT compaction_seq, 0 FROM sessions WHERE id = ?"
	if hasCount {
		query = "SELECT compaction_seq, COALESCE(compaction_count, 0) FROM sessions WHERE id = ?"
	}
	var startSeq, compactionCount int
	err := tx.QueryRowContext(ctx, query, sessionID).Scan(&startSeq, &compactionCount)
	if errors.Is(err, sql.ErrNoRows) {
		return -1, nil
	}
	if err != nil {
		return 0, fmt.Errorf("load compaction boundary: %w", err)
	}
	if startSeq < 0 || (startSeq == 0 && compactionCount <= 0) {
		return -1, nil
	}
	var active bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM messages WHERE session_id = ? AND sequence >= ?)", sessionID, startSeq).Scan(&active); err != nil {
		return 0, fmt.Errorf("load active context: %w", err)
	}
	if !active {
		return -1, nil
	}
	return startSeq, nil
}

// Advance publishes the new boundary and cache route and invalidates the old
// provider checkpoint, all in the transaction that appended the summary.
func Advance(ctx context.Context, tx *sql.Tx, sessionID string, startSeq int, routingID string, hasCount, hasRoutingID bool) error {
	set := []string{"compaction_seq = ?", "updated_at = ?"}
	args := []any{startSeq, time.Now()}
	if hasCount {
		set = append(set, "compaction_count = COALESCE(compaction_count, 0) + 1")
	}
	if hasRoutingID {
		set = append(set, "cache_routing_id = ?")
		args = append(args, routingID)
	}
	query := "UPDATE sessions SET " + strings.Join(set, ", ") + " WHERE id = ?"
	if _, err := tx.ExecContext(ctx, query, append(args, sessionID)...); err != nil {
		return fmt.Errorf("update compaction metadata: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM session_provider_state WHERE session_id = ?`, sessionID); err != nil {
		return fmt.Errorf("reset provider state for compaction: %w", err)
	}
	return nil
}
