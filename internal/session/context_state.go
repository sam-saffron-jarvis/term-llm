package session

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/compactiondb"
	"github.com/term-llm/term-llm/internal/session/transcriptprefix"
)

// HasCompactionBoundary reports whether a session has an explicit persisted
// compaction boundary. Checking the count (or a positive sequence from older
// persisted sessions) avoids treating a zero-value Session as compacted at
// sequence 0.
func HasCompactionBoundary(sess *Session) bool {
	return sess != nil && sess.CompactionSeq >= 0 && (sess.CompactionCount > 0 || sess.CompactionSeq > 0)
}

// LoadActiveMessages loads the messages that should be sent as active LLM
// context for a session. If the session has been compacted, older scrollback
// rows are intentionally skipped and callers receive only rows at/after the
// compaction boundary.
func LoadActiveMessages(ctx context.Context, store Store, sess *Session) ([]Message, error) {
	if store == nil || sess == nil {
		return nil, nil
	}
	if HasCompactionBoundary(sess) {
		messages, err := store.GetMessagesFrom(ctx, sess.ID, sess.CompactionSeq, 0)
		if err != nil || len(messages) > 0 {
			return messages, err
		}
		// A stale boundary should not silently erase active context. Fall back to
		// the full history and best-effort clear the boundary so later appends do
		// not make the stale sequence become active again.
		clearCompactionBoundary(ctx, store, sess)
		return store.GetMessages(ctx, sess.ID, 0, 0)
	}
	return store.GetMessages(ctx, sess.ID, 0, 0)
}

func clearCompactionBoundary(ctx context.Context, store Store, sess *Session) {
	if store == nil || sess == nil || !HasCompactionBoundary(sess) {
		return
	}
	sess.CompactionSeq = -1
	sess.CompactionCount = 0
	if clearer, ok := store.(interface {
		ClearCompactionBoundary(context.Context, string) error
	}); ok {
		_ = clearer.ClearCompactionBoundary(ctx, sess.ID)
	}
}

func persistCompactionTailHints(ctx context.Context, store Store, sess *Session, messageIDs []int64) {
	if store == nil || sess == nil || len(messageIDs) == 0 {
		return
	}
	if persister, ok := store.(interface {
		PersistCompactionTailHints(context.Context, string, []int64) error
	}); ok {
		_ = persister.PersistCompactionTailHints(ctx, sess.ID, messageIDs)
	}
}

// LoadInitialScrollbackWithBoundary loads the messages needed for the first UI
// paint while also returning the index where active LLM context begins. For
// compacted sessions it loads only rows at/after the persisted boundary so long
// resumes avoid an eager full-transcript read; callers may load older display
// history lazily if needed.
func LoadInitialScrollbackWithBoundary(ctx context.Context, store Store, sess *Session) ([]Message, int, error) {
	if store == nil || sess == nil {
		return nil, 0, nil
	}
	if !HasCompactionBoundary(sess) {
		return LoadScrollbackWithBoundary(ctx, store, sess)
	}
	messages, err := store.GetMessagesFrom(ctx, sess.ID, sess.CompactionSeq, 0)
	if err != nil {
		return nil, 0, err
	}
	if len(messages) > 0 {
		var persistedTailIDs []int64
		messages, persistedTailIDs = markCompactionDisplayTailsForPersistence(messages)
		persistCompactionTailHints(ctx, store, sess, persistedTailIDs)
		return messages, 0, nil
	}
	// Stale boundary: fall back to the full scrollback path so the UI and model do
	// not start from an empty transcript.
	return LoadScrollbackWithBoundary(ctx, store, sess)
}

// LoadScrollbackWithBoundary loads all persisted messages for display while
// also returning the index where active LLM context begins.
func LoadScrollbackWithBoundary(ctx context.Context, store Store, sess *Session) ([]Message, int, error) {
	if store == nil || sess == nil {
		return nil, 0, nil
	}
	messages, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		return nil, 0, err
	}
	if !HasCompactionBoundary(sess) {
		return messages, 0, nil
	}
	for i, msg := range messages {
		if msg.Sequence >= sess.CompactionSeq {
			var persistedTailIDs []int64
			messages, persistedTailIDs = markCompactionDisplayTailsForPersistence(messages)
			// Legacy compacted sessions may predate persisted display-tail hints.
			// Backfill the hints best-effort so future loads skip duplicate detection.
			persistCompactionTailHints(ctx, store, sess, persistedTailIDs)
			return messages, i, nil
		}
	}
	// If the persisted boundary is stale (for example after an older replace), do
	// not hide all history from the model/UI. Treat the full scrollback as active
	// and best-effort clear the persisted boundary.
	clearCompactionBoundary(ctx, store, sess)
	return messages, 0, nil
}

// ApplyCompaction persists a compaction result, appends the compacted rows to
// the caller's scrollback snapshot, returns the new active start index, refreshes
// session metadata when possible (with the new cache routing ID even if the
// refresh fails), and best-effort clears any persisted context
// estimate baseline so future turns don't seed context management with
// pre-compaction token counts. The full argument is the caller's scrollback
// snapshot and may be nil for non-UI owners that only need persistence. Its
// path notes and skill instructions, or else those of the saved active
// messages, are added to the result.
func ApplyCompaction(ctx context.Context, store Store, sess *Session, full []Message, result *engine.CompactionResult) ([]Message, int, *Session, error) {
	replaced := full
	if full == nil && result != nil {
		var err error
		if replaced, err = LoadActiveMessages(ctx, store, sess); err != nil {
			return nil, 0, sess, fmt.Errorf("load messages to compact: %w", err)
		}
	}
	return applyCompaction(ctx, store, sess, full, replaced, result, true, func(ctx context.Context, target *Session, rows []Message, routing string) error {
		return compactMessagesWithCacheRoutingID(ctx, store, target.ID, rows, routing)
	})
}

// applyCompaction keeps the path notes and skill instructions in replaced.
func applyCompaction(ctx context.Context, store Store, sess *Session, full, replaced []Message, result *engine.CompactionResult, resetEstimate bool, write func(context.Context, *Session, []Message, string) error) ([]Message, int, *Session, error) {
	activeStart := len(full)
	if result == nil {
		return full, activeStart, sess, nil
	}

	newSessionMsgs := make([]Message, 0, len(result.NewMessages))
	sessionID := ""
	if sess != nil {
		sessionID = sess.ID
	}
	for _, msg := range compactiondb.DropLeadingSystem(result.NewMessages) {
		newSessionMsgs = append(newSessionMsgs, *NewMessage(sessionID, msg, -1))
	}
	newSessionMsgs = retainDeveloperContext(sessionID, replaced, newSessionMsgs, result)
	markNewCompactionTailRows(newSessionMsgs)

	routingID := result.EnsureCacheRoutingID()
	var refreshed *Session
	if sess != nil {
		copy := *sess
		refreshed = &copy
	}
	if store != nil && sess != nil {
		if err := write(ctx, refreshed, newSessionMsgs, routingID); err != nil {
			return full, activeStart, sess, err
		}
		// Once CompactMessages succeeds, the persistence boundary has moved. Treat
		// the context-estimate reset and metadata refresh as best-effort so callers
		// still update their active in-memory context and don't diverge from the DB.
		bestEffortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if resetEstimate {
			_ = ResetContextEstimate(bestEffortCtx, store, refreshed)
		} else { // Already committed by the guarded writer.
			refreshed.LastTotalTokens, refreshed.LastMessageCount, refreshed.LastContextWindow = 0, 0, 0
		}
		if got, err := store.Get(bestEffortCtx, sess.ID); err == nil && got != nil {
			refreshed = got
		}
	}

	if refreshed != nil {
		refreshed.CacheRoutingID = routingID
	}
	updated := append(append([]Message(nil), full...), newSessionMsgs...)
	return updated, activeStart, refreshed, nil
}

// retainDeveloperContext copies the latest of each path note and skill
// instructions in replaced, which summaries leave out, to right after the
// summary: into the rows that are saved and the result for the running turn.
func retainDeveloperContext(sessionID string, replaced, compacted []Message, result *engine.CompactionResult) []Message {
	seen := map[string]bool{"": true}
	for i := range compacted {
		seen[retainedDeveloperContextKey(compacted[i])] = true
	}
	var rows []Message
	var messages []core.Message
	for _, message := range slices.Backward(replaced) {
		if key := retainedDeveloperContextKey(message); !seen[key] {
			seen[key] = true
			row := NewMessage(sessionID, core.Message{Role: message.Role, Parts: message.Parts}, -1)
			rows, messages = slices.Insert(rows, 0, *row), slices.Insert(messages, 0, row.ToLLMMessage())
		}
	}

	at := 1 + slices.IndexFunc(compacted, IsInternalCompactionSummaryMessage)
	if at < len(compacted) && IsSyntheticCompactionAckMessage(compacted[at]) {
		at++
	}
	system := len(result.NewMessages) - len(compacted)
	result.NewMessages = slices.Insert(slices.Clip(result.NewMessages), system+at, messages...)
	if result.Info != nil {
		result.Info.AfterTokens += engine.EstimateMessageTokens(messages)
	}
	return slices.Insert(compacted, at, rows...)
}

func markNewCompactionTailRows(messages []Message) {
	summaryIdx := -1
	for i := range messages {
		if IsInternalCompactionSummaryMessage(messages[i]) {
			summaryIdx = i
			break
		}
	}
	if summaryIdx < 0 {
		return
	}
	for i := summaryIdx + 1; i < len(messages); i++ {
		messages[i].CompactionTail = true
	}
}

// MarkCompactionDisplayTails returns messages with CompactionTail set on rows
// that repeat earlier ones after a summary, for sessions saved without it.
func MarkCompactionDisplayTails(messages []Message) []Message {
	marked, _ := markCompactionDisplayTailsForPersistence(messages)
	return marked
}

func markCompactionDisplayTailsForPersistence(messages []Message) ([]Message, []int64) {
	if len(messages) == 0 {
		return messages, nil
	}
	out := append([]Message(nil), messages...)
	var fingerprints []string
	var persistedTailIDs []int64
	for i := 0; i < len(out); i++ {
		if !IsInternalCompactionSummaryMessage(out[i]) {
			continue
		}
		ackWasTail := i+1 < len(out) && out[i+1].CompactionTail
		if persistedCompactionTailAlreadyMarked(out, i) {
			if !ackWasTail && i+1 < len(out) && IsSyntheticCompactionAckMessage(out[i+1]) && out[i+1].CompactionTail && out[i+1].ID != 0 {
				persistedTailIDs = append(persistedTailIDs, out[i+1].ID)
			}
			continue
		}
		if fingerprints == nil {
			fingerprints = make([]string, len(out))
			for j := range out {
				fingerprints[j] = messageDisplayFingerprint(out[j])
			}
		}
		start, dupLen := compactionDuplicateTailRange(out, fingerprints, i)
		if dupLen > 0 {
			// The rows from just after the summary through the retained raw suffix
			// are compacted active context. They remain in m.messages / active loads,
			// but are already visible in the pre-compaction transcript, so display
			// renderers should suppress them instead of echoing them a second time.
			for j := i + 1; j < start+dupLen && j < len(out); j++ {
				if out[j].CompactionTail {
					continue
				}
				out[j].CompactionTail = true
				if out[j].ID != 0 {
					persistedTailIDs = append(persistedTailIDs, out[j].ID)
				}
			}
			continue
		}
		if i+1 < len(out) && IsSyntheticCompactionAckMessage(out[i+1]) && !out[i+1].CompactionTail {
			out[i+1].CompactionTail = true
			if out[i+1].ID != 0 {
				persistedTailIDs = append(persistedTailIDs, out[i+1].ID)
			}
		}
	}
	return out, persistedTailIDs
}

func persistedCompactionTailAlreadyMarked(messages []Message, summaryIdx int) bool {
	if summaryIdx+1 >= len(messages) {
		return false
	}
	if messages[summaryIdx+1].CompactionTail {
		return true
	}
	if IsSyntheticCompactionAckMessage(messages[summaryIdx+1]) && summaryIdx+2 < len(messages) && messages[summaryIdx+2].CompactionTail {
		messages[summaryIdx+1].CompactionTail = true
		return true
	}
	return false
}

func compactionDuplicateTailRange(messages []Message, fingerprints []string, summaryIdx int) (int, int) {
	if summaryIdx <= 0 || summaryIdx+1 >= len(messages) {
		return -1, 0
	}

	candidates := []int{summaryIdx + 1}
	if IsSyntheticCompactionAckMessage(messages[summaryIdx+1]) {
		candidates = append(candidates, summaryIdx+2)
	}

	bestStart, bestLen := -1, 0
	for _, start := range candidates {
		if start >= len(messages) {
			continue
		}
		maxLen := summaryIdx
		if after := len(messages) - start; after < maxLen {
			maxLen = after
		}
		if overlap := transcriptprefix.SuffixPrefixOverlap(fingerprints[:summaryIdx], fingerprints[start:start+maxLen]); overlap > bestLen {
			bestStart, bestLen = start, overlap
		}
	}
	return bestStart, bestLen
}

// syntheticCompactionAckText mirrors the acknowledgement the engine inserts
// after a compaction summary. It is defined by the producer so tail detection
// cannot drift from the text actually persisted.
const syntheticCompactionAckText = engine.CompactionAckText

// IsSyntheticCompactionAckMessage reports whether msg is the internal assistant
// acknowledgement inserted after a context-compaction summary. It deliberately
// matches the persisted TextContent representation used by compaction-tail
// detection so exporting this predicate does not widen persistence behavior.
func IsSyntheticCompactionAckMessage(msg Message) bool {
	if msg.Role != core.RoleAssistant {
		return false
	}
	return strings.TrimSpace(msg.TextContent) == syntheticCompactionAckText
}

func messageDisplayFingerprint(msg Message) string {
	parts, err := json.Marshal(msg.Parts)
	if err != nil {
		parts = []byte(msg.TextContent)
	}
	return string(msg.Role) + "\x00" + msg.TextContent + "\x00" + string(parts)
}

// IsInternalCompactionSummaryMessage reports whether msg contains term-llm's
// internal context-compaction summary payload.
func IsInternalCompactionSummaryMessage(msg Message) bool {
	if engine.IsInternalCompactionSummaryText(msg.TextContent) {
		return true
	}
	for _, part := range msg.Parts {
		if part.Type == core.PartText && engine.IsInternalCompactionSummaryText(part.Text) {
			return true
		}
	}
	return false
}

// LLMActiveMessages converts the active slice of session messages into LLM
// messages, injecting systemPrompt only when the active context doesn't already
// include a system message, then applies provider-safe conversation filtering.
func LLMActiveMessages(messages []Message, activeStart int, systemPrompt string) []core.Message {
	if activeStart < 0 || activeStart > len(messages) {
		activeStart = 0
	}
	messages = messages[activeStart:]

	out := make([]core.Message, 0, len(messages)+1)
	if (len(messages) == 0 || messages[0].Role != core.RoleSystem) && strings.TrimSpace(systemPrompt) != "" {
		out = append(out, core.SystemText(systemPrompt))
	}
	for i := range messages {
		out = append(out, messages[i].ToLLMMessage())
	}
	return core.FilterConversationMessages(out)
}

func retainedDeveloperContextKey(message Message) string {
	if message.Role != core.RoleDeveloper {
		return ""
	}
	for _, part := range message.Parts {
		switch part.Type {
		case core.PartPathNote:
			if part.PathNote != nil {
				return fmt.Sprintf("path-note\x00%s\x00%d", part.PathNote.SourceSessionID, part.PathNote.AnchorMessageID)
			}
		case core.PartSkillActivation:
			if part.SkillActivation == nil {
				continue
			}
			provenance := part.SkillActivation
			return "skill\x00" + strings.Join([]string{provenance.Name, provenance.SourcePath, provenance.Origin, provenance.Execution}, "\x00")
		}
	}
	return ""
}

// ResetContextEstimate clears the persisted context estimate baseline for the
// session after compaction.
func ResetContextEstimate(ctx context.Context, store Store, sess *Session) error {
	if store == nil || sess == nil {
		return nil
	}
	if err := store.UpdateContextEstimate(ctx, sess.ID, 0, 0, 0); err != nil {
		return err
	}
	sess.LastTotalTokens = 0
	sess.LastContextWindow = 0
	sess.LastMessageCount = 0
	return nil
}
