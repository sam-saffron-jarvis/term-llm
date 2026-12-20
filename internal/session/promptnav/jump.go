package promptnav

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// QueryPromptTurnRows validates promptID as a visible user prompt and streams
// its complete turn (bounded by JumpMaxPhysicalRows and JumpMaxDecodedBytes,
// stopping at the next non-hidden user row including flagged compaction tails)
// to scan inside one read-only SQLite transaction.
func QueryPromptTurnRows(
	ctx context.Context,
	db *sql.DB,
	flags SchemaFlags,
	sessionID string,
	promptID int64,
	selectCols string,
	errNotFound error,
	scan func(*sql.Rows) error,
) (int64, error) {
	if promptID <= 0 {
		return 0, fmt.Errorf("prompt id must be positive")
	}
	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, fmt.Errorf("begin transcript prompt turn read: %w", err)
	}
	defer tx.Rollback()

	rev, err := readSessionRev(ctx, tx, sessionID, flags, errNotFound)
	if err != nil {
		return 0, err
	}

	start, promptBytes, ok, err := validatePromptJumpAnchor(ctx, tx, flags, sessionID, promptID)
	if err != nil {
		return 0, err
	}
	if !ok {
		return rev, tx.Commit()
	}

	end, err := scanPromptTurnEnd(ctx, tx, flags, sessionID, start, promptBytes)
	if err != nil {
		return 0, err
	}

	rows, err := tx.QueryContext(ctx,
		"SELECT "+selectCols+" FROM messages WHERE session_id = ? AND role <> 'system' AND (sequence, id) >= (?, ?) AND (sequence, id) <= (?, ?) ORDER BY sequence ASC, id ASC",
		sessionID, start.seq, start.id, end.seq, end.id,
	)
	if err != nil {
		return 0, fmt.Errorf("query transcript prompt turn: %w", err)
	}
	scanErr := scan(rows)
	closeErr := rows.Close()
	if scanErr != nil {
		return 0, scanErr
	}
	if closeErr != nil {
		return 0, fmt.Errorf("close transcript prompt turn: %w", closeErr)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit transcript prompt turn read: %w", err)
	}
	return rev, nil
}

func validatePromptJumpAnchor(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, promptID int64) (tuple, int, bool, error) {
	tailExpr, clientIDExpr := sqlExpressions(flags)
	maxBytes := effectiveSinglePromptLimit(JumpMaxDecodedBytes)

	var (
		t               tuple
		role            string
		compactionTail  bool
		payloadBytes    int
		partsJSON       string
		textContent     string
		clientMessageID string
	)
	err := tx.QueryRowContext(ctx, `
		SELECT id, sequence, role, `+tailExpr+`,
		       `+payloadColumns("role = 'user' AND NOT "+tailExpr, clientIDExpr)+`
		FROM messages
		WHERE session_id = ? AND id = ?`, maxBytes, maxBytes, sessionID, promptID).Scan(
		&t.id, &t.seq, &role, &compactionTail, &payloadBytes, &partsJSON, &textContent, &clientMessageID,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return tuple{}, 0, false, nil
	}
	if err != nil {
		return tuple{}, 0, false, fmt.Errorf("lookup prompt jump anchor: %w", err)
	}
	if role != string(core.RoleUser) || compactionTail {
		return tuple{}, 0, false, nil
	}
	if payloadBytes > maxBytes {
		return tuple{}, 0, false, ErrTurnTooLarge
	}
	_, visible, err := projectFromJSON(partsJSON, textContent, clientMessageID)
	if err != nil {
		return tuple{}, 0, false, err
	}
	if !visible {
		return tuple{}, 0, false, nil
	}
	return t, payloadBytes, true, nil
}

func scanPromptTurnEnd(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, start tuple, promptBytes int) (tuple, error) {
	end, _, _, err := scanPromptTurnEndWithUsage(ctx, tx, flags, sessionID, start, promptBytes)
	return end, err
}

func scanPromptTurnEndWithUsage(ctx context.Context, tx *sql.Tx, flags SchemaFlags, sessionID string, start tuple, promptBytes int) (tuple, int, int, error) {
	rowCap := max(1, JumpMaxPhysicalRows)
	byteCap := max(1, JumpMaxDecodedBytes)
	singleMax := effectiveSinglePromptLimit(byteCap)
	_, clientIDExpr := sqlExpressions(flags)

	cursor := start
	end := start
	scannedRows := 1
	totalBytes := promptBytes
	if totalBytes > byteCap {
		return tuple{}, scannedRows, totalBytes, ErrTurnTooLarge
	}

	const batchSize = 64
	for {
		remainingRows := rowCap - scannedRows
		if remainingRows <= 0 {
			return tuple{}, scannedRows, totalBytes, ErrTurnTooLarge
		}
		fetchLimit := min(batchSize, remainingRows)
		step, err := scanPromptTurnBatch(ctx, tx, sessionID, cursor, clientIDExpr, fetchLimit, singleMax, byteCap, totalBytes)
		if err != nil {
			return tuple{}, scannedRows, totalBytes, err
		}
		scannedRows += step.physicalRows
		totalBytes = step.totalBytes
		if step.hasEnd {
			end = step.end
		}
		if step.hitBoundary || step.physicalRows < fetchLimit {
			return end, scannedRows, totalBytes, nil
		}
		cursor = step.lastTuple
	}
}

type turnBatchStep struct {
	end          tuple
	hasEnd       bool
	lastTuple    tuple
	physicalRows int
	totalBytes   int
	hitBoundary  bool
}

func scanPromptTurnBatch(
	ctx context.Context,
	tx *sql.Tx,
	sessionID string,
	cursor tuple,
	clientIDExpr string,
	fetchLimit int,
	singleMax int,
	byteCap int,
	totalBytes int,
) (turnBatchStep, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, sequence, role,
		       `+payloadColumns("role <> 'system'", clientIDExpr)+`
		FROM messages
		WHERE session_id = ? AND (sequence, id) > (?, ?)
		ORDER BY sequence ASC, id ASC
		LIMIT ?`, singleMax, byteCap, sessionID, cursor.seq, cursor.id, fetchLimit)
	if err != nil {
		return turnBatchStep{}, fmt.Errorf("scan transcript prompt turn: %w", err)
	}
	defer rows.Close()

	step := turnBatchStep{lastTuple: cursor, totalBytes: totalBytes}
	for rows.Next() {
		var (
			id              int64
			seq             int
			roleStr         string
			payloadBytes    int
			partsJSON       string
			textContent     string
			clientMessageID string
		)
		if err := rows.Scan(&id, &seq, &roleStr, &payloadBytes, &partsJSON, &textContent, &clientMessageID); err != nil {
			return step, fmt.Errorf("scan transcript prompt turn row: %w", err)
		}
		step.physicalRows++
		rowTuple := tuple{seq: seq, id: id}
		step.lastTuple = rowTuple

		role := core.Role(roleStr)
		if role == core.RoleSystem {
			continue
		}
		if role == core.RoleUser {
			if payloadBytes > singleMax {
				// Stop conservatively before an uninspectable user row.
				step.hitBoundary = true
				return step, nil
			}
			hidden, err := rowHiddenFromTranscript(role, partsJSON, textContent, clientMessageID)
			if err != nil {
				return step, err
			}
			if !hidden {
				// Any non-hidden user row (including compaction_tail, job_notification,
				// and compaction summaries) starts the next turn in canonical snapshot.
				step.hitBoundary = true
				return step, nil
			}
			if step.totalBytes+payloadBytes > byteCap {
				return step, ErrTurnTooLarge
			}
			step.totalBytes += payloadBytes
			continue
		}
		if payloadBytes > byteCap || step.totalBytes+payloadBytes > byteCap {
			return step, ErrTurnTooLarge
		}
		step.totalBytes += payloadBytes
		hidden, err := rowHiddenFromTranscript(role, partsJSON, textContent, clientMessageID)
		if err != nil {
			return step, err
		}
		if !hidden {
			step.end = rowTuple
			step.hasEnd = true
		}
	}
	if err := rows.Err(); err != nil {
		return step, fmt.Errorf("iterate transcript prompt turn: %w", err)
	}
	return step, nil
}

func rowHiddenFromTranscript(role core.Role, partsJSON, textContent, clientMessageID string) (bool, error) {
	if role == core.RoleSystem {
		return true, nil
	}
	var parts []struct {
		Type     core.PartType
		Text     string
		PathNote *struct{}
	}
	if err := json.Unmarshal([]byte(partsJSON), &parts); err != nil {
		return false, fmt.Errorf("decode transcript turn parts: %w", err)
	}
	if role == core.RoleDeveloper {
		for _, p := range parts {
			if p.Type == core.PartPathNote && p.PathNote != nil {
				return false, nil
			}
		}
		return true, nil
	}
	if role != core.RoleUser {
		return false, nil
	}
	var raw strings.Builder
	for _, p := range parts {
		if p.Type == core.PartGoalSteering || p.Type == core.PartStallGuardNudge {
			return true, nil
		}
		if p.Type == core.PartText && p.Text != "" {
			raw.WriteString(p.Text)
		}
	}
	return isLegacyGoalSteering(raw.String(), textContent, clientMessageID), nil
}
