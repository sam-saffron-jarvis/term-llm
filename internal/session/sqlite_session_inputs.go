package session

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
	"github.com/term-llm/term-llm/internal/session/promptwindowdb"
)

// RefreshSessionInputs does not insert history, rewrite archived pre-compaction
// system rows, normalize equal tool settings, or touch any other session
// setting. All reads are repeated on busy retry.
func (s *SQLiteStore) RefreshSessionInputs(ctx context.Context, id, prompt, selectedTools string, equalTools func(string, string) bool, opts ...SessionInputRefreshOption) (SessionInputRefreshResult, error) {
	var result SessionInputRefreshResult
	err := retryOnBusy(ctx, 5, func() error {
		result = SessionInputRefreshResult{Prompt: prompt}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE sessions SET id = id WHERE 0"); err != nil {
			return fmt.Errorf("lock session inputs writer: %w", err)
		}
		err = tx.QueryRowContext(ctx, `SELECT COALESCE(tools,'') FROM sessions WHERE id=?`, id).Scan(&result.Tools)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		effectivePrompt := prompt
		if commit, ok := promptwindowdb.RefreshCommitFromContext(ctx); ok && s.hasPromptWindow {
			window, promptChanged, err := promptwindowdb.CommitCASTx(ctx, tx, id, prompt, commit.Binding, commit.Force)
			if err != nil {
				return err
			}
			effectivePrompt = window.Prompt
			result.Prompt = window.Prompt
			result.PromptChanged = promptChanged
		}
		activeStart := -1
		if s.hasCompactionSeq {
			activeStart, err = compactiondb.ActiveStart(ctx, tx, id, s.hasCompactionCount)
			if err != nil {
				return err
			}
		}
		updated, err := updateActiveLeadingSystemTx(ctx, tx, id, activeStart, effectivePrompt)
		if err != nil {
			return err
		}
		if updated != nil {
			result.Messages = append(result.Messages, *updated)
		}
		result.ToolsChanged = result.Tools != selectedTools
		if equalTools != nil {
			result.ToolsChanged = !equalTools(result.Tools, selectedTools)
		}
		if result.ToolsChanged {
			if _, err := tx.ExecContext(ctx, `UPDATE sessions SET tools=? WHERE id=?`, selectedTools, id); err != nil {
				return err
			}
			result.Tools = selectedTools
		}
		var rev int64
		if len(result.Messages) > 0 {
			if rev, err = s.bumpTranscriptRevPreservingRedo(ctx, tx, id); err != nil {
				return err
			}
		}
		if result.Changed() || slices.Contains(opts, ResetSessionInputProviderState) {
			if _, err := tx.ExecContext(ctx, compactiondb.ResetProviderStateSQL, id); err != nil {
				return err
			}
		}
		return s.commitWithOwnTranscriptRev(tx, id, rev)
	})
	if err != nil {
		return SessionInputRefreshResult{}, fmt.Errorf("refresh session inputs: %w", err)
	}
	return result, nil
}

// updateActiveLeadingSystemTx updates only the leading system message of the
// active context window (never archived pre-compaction rows).
func updateActiveLeadingSystemTx(ctx context.Context, tx *sql.Tx, id string, activeStart int, prompt string) (*Message, error) {
	query := `SELECT id, sequence, role, parts, COALESCE(text_content,'') FROM messages WHERE session_id=?`
	args := []any{id}
	if activeStart >= 0 {
		query += ` AND sequence>=?`
		args = append(args, activeStart)
	}
	query += ` ORDER BY sequence,id LIMIT 1`
	var msg Message
	var raw string
	err := tx.QueryRowContext(ctx, query, args...).Scan(&msg.ID, &msg.Sequence, &msg.Role, &raw, &msg.TextContent)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if msg.Role != core.RoleSystem {
		return nil, nil
	}
	if err := json.Unmarshal([]byte(raw), &msg.Parts); err != nil {
		return nil, fmt.Errorf("decode session prompt: %w", err)
	}
	parts := core.SystemText(prompt).Parts
	if msg.TextContent == prompt && reflect.DeepEqual(msg.Parts, parts) {
		return nil, nil
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET text_content=?, parts=? WHERE id=? AND session_id=?`, prompt, string(encoded), msg.ID, id); err != nil {
		return nil, err
	}
	msg.SessionID = id
	msg.TextContent = prompt
	msg.Parts = parts
	return &msg, nil
}
