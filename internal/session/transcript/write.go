package transcript

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/notificationdb"
	"github.com/term-llm/term-llm/internal/session/transcriptprefix"
)

// ResponseRunOwnedOutputKeys identifies response-owned assistant segments, tool
// results and events for durable output accounting, independently of content.
func ResponseRunOwnedOutputKeys(runID string, messages []core.Message) []string {
	keys := make([]string, 0, len(messages))
	for _, msg := range messages {
		if msg.ResponseID != runID {
			continue
		}
		switch msg.Role {
		case core.RoleAssistant:
			keys = append(keys, fmt.Sprintf("assistant:%d", msg.AssistantSegmentOrdinal))
		case core.RoleTool:
			callID := ""
			for _, part := range msg.Parts {
				if part.ToolResult != nil && part.ToolResult.ID != "" {
					callID = part.ToolResult.ID
					break
				}
				if part.ToolCall != nil && part.ToolCall.ID != "" {
					callID = part.ToolCall.ID
					break
				}
			}
			if callID != "" {
				keys = append(keys, "tool:"+callID)
			} else {
				keys = append(keys, "")
			}
		case core.RoleEvent:
			if msg.SegmentStartSequence > 0 || msg.SegmentEndSequence > 0 {
				keys = append(keys, fmt.Sprintf("event:%d:%d", msg.SegmentStartSequence, msg.SegmentEndSequence))
			} else {
				keys = append(keys, "")
			}
		}
	}
	return keys
}

// AddMessageWithTranscriptRev writes a row and reports its committed revision
// when supported, falling back only for stores without revision capability.
func AddMessageWithTranscriptRev(ctx context.Context, store session.Store, sessionID string, message *session.Message) (int64, error) {
	writer, ok := store.(session.TranscriptRevisionWriter)
	if !ok {
		if err := store.AddMessage(ctx, sessionID, message); err != nil {
			return 0, err
		}
		return 0, nil
	}
	rev, err := writer.AddMessageWithTranscriptRev(ctx, sessionID, message)
	if errors.Is(err, session.ErrTranscriptRevisionUnsupported) {
		if err := store.AddMessage(ctx, sessionID, message); err != nil {
			return 0, err
		}
		return 0, nil
	}
	return rev, err
}

// ChangedElsewhere reports whether another process has changed the transcript
// since this one last did.
func ChangedElsewhere(ctx context.Context, store session.Store, sessionID string) bool {
	reporter, reports := store.(session.OwnTranscriptRevReporter)
	indexer, indexes := store.(session.TranscriptIndexer)
	if !reports || !indexes {
		return false
	}
	own, wrote := reporter.OwnTranscriptRev(sessionID)
	if !wrote {
		return false
	}
	rev, err := indexer.TranscriptRev(ctx, sessionID)
	return err == nil && rev != own
}

// WriteTranscriptWithRev writes through ReplaceMessages, or ResetMessages
// when reset, reporting the committed transcript revision when supported.
func WriteTranscriptWithRev(ctx context.Context, store session.Store, sessionID string, messages []session.Message, reset bool) (int64, error) {
	plain := store.ReplaceMessages
	if reset {
		plain = store.ResetMessages
	}
	if writer, ok := store.(session.TranscriptRevisionWriter); ok {
		withRev := writer.ReplaceMessagesWithTranscriptRev
		if reset {
			withRev = writer.ResetMessagesWithTranscriptRev
		}
		if rev, err := withRev(ctx, sessionID, messages); !errors.Is(err, session.ErrTranscriptRevisionUnsupported) {
			return rev, err
		}
	}
	return 0, plain(ctx, sessionID, messages)
}

// WriteSnapshotWithRev writes a provider-derived snapshot through
// WriteTranscriptWithRev. On active-context replacements (!reset), unchanged
// leading rows keep persisted compaction_tail markers since core.Message cannot
// carry them.
func WriteSnapshotWithRev(ctx context.Context, store session.Store, sessionID string, snapshot []core.Message, reset bool) (int64, error) {
	messages := make([]session.Message, 0, len(snapshot))
	for _, msg := range snapshot {
		if msg.Role != "" {
			messages = append(messages, *session.NewMessage(sessionID, msg, -1))
		}
	}
	if !reset {
		ctx = transcriptprefix.WithPreserveCompactionTail(ctx)
	}
	return WriteTranscriptWithRev(ctx, store, sessionID, messages, reset)
}

// UpdateStreamingMessageWithTranscriptRev upserts streaming content and reports
// the committed revision when supported by the store.
func UpdateStreamingMessageWithTranscriptRev(ctx context.Context, store session.Store, sessionID string, message *session.Message, finalizeText bool) (int64, error) {
	writer, ok := store.(session.TranscriptRevisionWriter)
	if !ok {
		if err := session.UpdateStreamingMessage(ctx, store, sessionID, message, finalizeText); err != nil {
			return 0, err
		}
		return 0, nil
	}
	rev, err := writer.UpdateStreamingMessageWithTranscriptRev(ctx, sessionID, message, finalizeText)
	if errors.Is(err, session.ErrTranscriptRevisionUnsupported) {
		if err := session.UpdateStreamingMessage(ctx, store, sessionID, message, finalizeText); err != nil {
			return 0, err
		}
		return 0, nil
	}
	return rev, err
}

// LinkedToolHandoffReader is an optional read capability for durable peer handoffs.
type LinkedToolHandoffReader interface {
	PendingLinkedToolHandoff(context.Context, int64, string) ([]string, error)
}

func AsLinkedToolHandoffReader(store session.Store) (LinkedToolHandoffReader, bool) {
	if logging, ok := store.(*session.LoggingStore); ok {
		return AsLinkedToolHandoffReader(logging.Store)
	}
	reader, ok := store.(LinkedToolHandoffReader)
	return reader, ok
}

func ReadLinkedToolReceipt(ctx context.Context, store session.Store, sessionID, deviceID, key string) (notificationdb.LinkedToolReceipt, error) {
	if logging, ok := store.(*session.LoggingStore); ok {
		return ReadLinkedToolReceipt(ctx, logging.Store, sessionID, deviceID, key)
	}
	if reader, ok := store.(interface {
		ReadLinkedToolReceipt(context.Context, string, string, string) (notificationdb.LinkedToolReceipt, error)
	}); ok {
		return reader.ReadLinkedToolReceipt(ctx, sessionID, deviceID, key)
	}
	return notificationdb.LinkedToolReceipt{}, nil
}

// AppendTurnInput stores the rows that open a turn, in order, before the model
// is called: a turn whose input is not durable must not run. Stores with batch
// capability, which every writable session store has, commit every row or none
// and count user turns in the same transaction. Others stop at the first row
// that is not stored and may keep the rows before it.
func AppendTurnInput(ctx context.Context, store session.Store, sessionID string, rows ...*session.Message) error {
	if writer, ok := store.(session.BatchTranscriptRevisionWriter); ok && session.SupportsBatchTranscriptWriter(store) {
		if _, err := writer.AppendMessagesWithTranscriptRev(ctx, sessionID, rows); err != nil {
			return fmt.Errorf("save turn input to session %s: %w", sessionID, err)
		}
		return nil
	}
	for _, row := range rows {
		if err := store.AddMessage(ctx, sessionID, row); err != nil {
			return fmt.Errorf("save %s message to session %s: %w", row.Role, sessionID, err)
		}
		if row.Role == core.RoleUser {
			_ = store.IncrementUserTurns(ctx, sessionID)
		}
	}
	return nil
}

// DiscardPendingAssistant removes messageID from sessionID's durable active
// context when it is present as an assistant row, preserving every other row's
// durable metadata. Callers pass write to apply their fencing/revision wrapper
// (such as a response-run fence); if write is nil, it writes through
// store.ReplaceMessages using ctx directly.
func DiscardPendingAssistant(ctx context.Context, store session.Store, sessionID string, messageID int64, write func([]session.Message) error) (bool, error) {
	if store == nil || sessionID == "" || messageID <= 0 {
		return false, nil
	}
	sess, err := store.Get(ctx, sessionID)
	if err != nil {
		return false, fmt.Errorf("load session %s: %w", sessionID, err)
	}
	if sess == nil {
		return false, nil
	}
	active, err := session.LoadActiveMessages(ctx, store, sess)
	if err != nil {
		return false, fmt.Errorf("load active transcript for %s: %w", sessionID, err)
	}
	idx := -1
	for i := range active {
		if active[i].ID == messageID && active[i].Role == core.RoleAssistant {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	trimmed := make([]session.Message, 0, len(active)-1)
	trimmed = append(trimmed, active[:idx]...)
	trimmed = append(trimmed, active[idx+1:]...)
	if write == nil {
		write = func(rows []session.Message) error {
			return store.ReplaceMessages(ctx, sessionID, rows)
		}
	}
	if err := write(trimmed); err != nil {
		return false, err
	}
	return true, nil
}

// RefreshSessionMeta reloads session metadata after a transcript replacement.
// The store owns turn counters and the compaction boundary; only an empty
// summary is filled from the first user message in snapshot.
func RefreshSessionMeta(ctx context.Context, store, goalStore session.Store, meta *session.Session, sessionID string, snapshot []core.Message) error {
	if meta == nil || store == nil {
		return nil
	}
	refreshed, err := store.Get(ctx, sessionID)
	if err != nil || refreshed == nil {
		return err
	}
	*meta = *refreshed
	if meta.Summary != "" {
		return nil
	}
	updated := *meta
	for _, msg := range snapshot {
		if msg.Role != core.RoleUser {
			continue
		}
		if text := session.NewMessage(sessionID, msg, -1).TextContent; text != "" {
			updated.Summary = session.TruncateSummary(text)
			break
		}
	}
	if updated.Summary == "" {
		return nil
	}
	if goalStore != nil && strings.TrimSpace(sessionID) != "" {
		if goalMeta, refreshErr := goalStore.Get(ctx, sessionID); refreshErr == nil && goalMeta != nil {
			updated.Goal = goalMeta.Goal.Clone()
		}
	}
	if err := store.Update(ctx, &updated); err != nil {
		return err
	}
	*meta = updated
	return nil
}
