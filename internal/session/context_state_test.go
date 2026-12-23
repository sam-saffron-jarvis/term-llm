package session

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

func TestCompactionMessagePredicates(t *testing.T) {
	ackText := syntheticCompactionAckText
	persistedAck := NewMessage("session", core.AssistantText(ackText), -1)
	if !IsSyntheticCompactionAckMessage(*persistedAck) {
		t.Fatalf("ack predicate rejected NewMessage-derived row %#v", persistedAck)
	}
	for _, msg := range []Message{
		{Role: core.RoleUser, TextContent: ackText},
		{Role: core.RoleAssistant, TextContent: "ordinary answer"},
		// Persistence historically keys this predicate from TextContent. Keep a
		// parts-only row from widening compaction-tail marking behavior.
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: ackText}}},
	} {
		if IsSyntheticCompactionAckMessage(msg) {
			t.Fatalf("ack predicate accepted %#v", msg)
		}
	}

	summary := "[Context Compaction]\ninternal summary"
	if !IsInternalCompactionSummaryMessage(Message{TextContent: summary}) {
		t.Fatal("internal summary TextContent was not recognized")
	}
	if !IsInternalCompactionSummaryMessage(Message{Parts: []core.Part{{Type: core.PartText, Text: summary}}}) {
		t.Fatal("internal summary part was not recognized")
	}
}

func newContextStateTestStore(t *testing.T) Store {
	t.Helper()
	store, err := NewSQLiteStore(Config{Enabled: true, Path: ":memory:"})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func seedContextStateSession(t *testing.T, ctx context.Context, store Store) *Session {
	t.Helper()
	sess := &Session{ID: NewID(), Provider: "test", Model: "model", CreatedAt: time.Now(), UpdatedAt: time.Now(), CompactionSeq: -1, LastTotalTokens: 999, LastMessageCount: 42, LastContextWindow: 2048}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatalf("Create: %v", err)
	}
	msgs := []core.Message{
		core.SystemText("system"),
		core.UserText("old user"),
		core.AssistantText("old assistant"),
	}
	for _, msg := range msgs {
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, msg, -1)); err != nil {
			t.Fatalf("AddMessage: %v", err)
		}
	}
	return sess
}

func TestLoadActiveMessagesUsesCompactionBoundary(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)

	compactRows := []Message{*NewMessage(sess.ID, core.UserText("summary"), -1), *NewMessage(sess.ID, core.AssistantText("ack"), -1)}
	if err := store.CompactMessages(ctx, sess.ID, compactRows); err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	refreshed, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	active, err := LoadActiveMessages(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadActiveMessages: %v", err)
	}
	if len(active) != 2 || active[0].TextContent != "summary" || active[1].TextContent != "ack" {
		t.Fatalf("active messages = %#v, want compacted rows only", active)
	}
}

func TestLoadActiveMessagesUsesLatestCompactionBoundary(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)

	if err := store.CompactMessages(ctx, sess.ID, []Message{
		*NewMessage(sess.ID, core.UserText("first summary"), -1),
		*NewMessage(sess.ID, core.AssistantText("first ack"), -1),
	}); err != nil {
		t.Fatalf("first CompactMessages: %v", err)
	}
	first, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get first: %v", err)
	}
	firstSeq := first.CompactionSeq
	activeAfterFirst, err := LoadActiveMessages(ctx, store, first)
	if err != nil {
		t.Fatalf("LoadActiveMessages first: %v", err)
	}
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("second summary"), core.AssistantText("second ack")}}
	if _, _, _, err := ApplyCompaction(ctx, store, first, activeAfterFirst, result); err != nil {
		t.Fatalf("second ApplyCompaction: %v", err)
	}
	second, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get second: %v", err)
	}
	if second.CompactionCount != 2 {
		t.Fatalf("CompactionCount = %d, want 2", second.CompactionCount)
	}
	if second.CompactionSeq <= firstSeq {
		t.Fatalf("second CompactionSeq = %d, want greater than first %d", second.CompactionSeq, firstSeq)
	}
	active, err := LoadActiveMessages(ctx, store, second)
	if err != nil {
		t.Fatalf("LoadActiveMessages second: %v", err)
	}
	if len(active) != 2 || active[0].TextContent != "second summary" || active[1].TextContent != "second ack" {
		t.Fatalf("active after second compaction = %#v, want second compacted rows only", active)
	}
}

func TestLoadActiveMessagesUsesFullHistoryWithoutBoundary(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)

	active, err := LoadActiveMessages(ctx, store, sess)
	if err != nil {
		t.Fatalf("LoadActiveMessages: %v", err)
	}
	if len(active) != 3 {
		t.Fatalf("len(active) = %d, want 3", len(active))
	}
}

type initialScrollbackCountingStore struct {
	*SQLiteStore
	getMessagesCalls     int
	getMessagesFromCalls int
}

func (s *initialScrollbackCountingStore) GetMessages(ctx context.Context, sessionID string, limit, offset int) ([]Message, error) {
	s.getMessagesCalls++
	return s.SQLiteStore.GetMessages(ctx, sessionID, limit, offset)
}

func (s *initialScrollbackCountingStore) GetMessagesFrom(ctx context.Context, sessionID string, fromSeq, limit int) ([]Message, error) {
	s.getMessagesFromCalls++
	return s.SQLiteStore.GetMessagesFrom(ctx, sessionID, fromSeq, limit)
}

func TestLoadInitialScrollbackWithBoundaryStartsAtCompactionSeq(t *testing.T) {
	ctx := context.Background()
	sqliteStore, err := NewSQLiteStore(Config{Enabled: true, Path: ":memory:"})
	if err != nil {
		t.Fatalf("NewSQLiteStore: %v", err)
	}
	t.Cleanup(func() { _ = sqliteStore.Close() })
	store := &initialScrollbackCountingStore{SQLiteStore: sqliteStore}
	sess := seedContextStateSession(t, ctx, store)
	if err := store.CompactMessages(ctx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("summary"), -1)}); err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	refreshed, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	initial, idx, err := LoadInitialScrollbackWithBoundary(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadInitialScrollbackWithBoundary: %v", err)
	}
	if idx != 0 {
		t.Fatalf("idx = %d, want 0 for compacted initial tail", idx)
	}
	if len(initial) != 1 || initial[0].Sequence < refreshed.CompactionSeq || initial[0].TextContent != "summary" {
		t.Fatalf("initial messages = %#v, want post-compaction tail only", initial)
	}
	if store.getMessagesFromCalls != 1 {
		t.Fatalf("GetMessagesFrom calls = %d, want 1", store.getMessagesFromCalls)
	}
	if store.getMessagesCalls != 0 {
		t.Fatalf("GetMessages calls = %d, want 0", store.getMessagesCalls)
	}
}

func TestLoadScrollbackWithBoundary(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	if err := store.CompactMessages(ctx, sess.ID, []Message{*NewMessage(sess.ID, core.UserText("summary"), -1)}); err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	refreshed, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	all, idx, err := LoadScrollbackWithBoundary(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadScrollbackWithBoundary: %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("len(all) = %d, want 4", len(all))
	}
	if idx != 3 {
		t.Fatalf("idx = %d, want 3", idx)
	}
}

func TestApplyCompactionPersistsAppendsRefreshesAndClearsEstimate(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	full, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}

	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("compact summary"), core.AssistantText("ack")}}
	updated, activeStart, refreshed, err := ApplyCompaction(ctx, store, sess, full, result)
	if err != nil {
		t.Fatalf("ApplyCompaction: %v", err)
	}
	if activeStart != len(full) {
		t.Fatalf("activeStart = %d, want %d", activeStart, len(full))
	}
	if len(updated) != len(full)+2 {
		t.Fatalf("len(updated) = %d, want %d", len(updated), len(full)+2)
	}
	if refreshed == nil || refreshed.CompactionSeq < 0 || refreshed.CompactionCount != 1 {
		t.Fatalf("refreshed = %#v, want compaction metadata", refreshed)
	}
	if refreshed.LastTotalTokens != 0 || refreshed.LastMessageCount != 0 || refreshed.LastContextWindow != 0 {
		t.Fatalf("context estimate = (%d,%d,%d), want cleared", refreshed.LastTotalTokens, refreshed.LastMessageCount, refreshed.LastContextWindow)
	}
	active, err := LoadActiveMessages(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadActiveMessages: %v", err)
	}
	if len(active) != 2 || active[0].TextContent != "compact summary" {
		t.Fatalf("persisted active = %#v, want compacted rows", active)
	}
}

func TestApplyCompactionDropsPersistedSystemAndReinjectsCurrentPrompt(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	full, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}

	result := &engine.CompactionResult{NewMessages: []core.Message{
		core.SystemText("old compaction-time instructions"),
		core.UserText("[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>"),
		core.AssistantText("I've reviewed the context summary. I'll continue from where we left off."),
	}}
	updated, activeStart, refreshed, err := ApplyCompaction(ctx, store, sess, full, result)
	if err != nil {
		t.Fatalf("ApplyCompaction: %v", err)
	}
	if activeStart != len(full) {
		t.Fatalf("activeStart = %d, want %d", activeStart, len(full))
	}
	if len(updated) != len(full)+2 {
		t.Fatalf("len(updated) = %d, want old scrollback + summary/ack only", len(updated))
	}
	if strings.Contains(strings.Join(messageTexts(updated[activeStart:]), "\n"), "old compaction-time instructions") {
		t.Fatalf("compaction-time system prompt should not be persisted in compacted rows: %#v", updated[activeStart:])
	}

	active, err := LoadActiveMessages(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadActiveMessages: %v", err)
	}
	if len(active) != 2 || active[0].Role != core.RoleUser || !engine.IsInternalCompactionSummaryText(active[0].TextContent) {
		t.Fatalf("persisted active rows = %#v, want summary + ack without pinned system", active)
	}
	llmActive := LLMActiveMessages(active, 0, "new current instructions")
	if len(llmActive) < 2 || llmActive[0].Role != core.RoleSystem || core.MessageText(llmActive[0]) != "new current instructions" {
		t.Fatalf("LLMActiveMessages did not inject current system prompt: %#v", llmActive)
	}
	if !llmActive[1].CacheAnchor {
		t.Fatalf("persisted compaction summary should rebuild with CacheAnchor=true: %#v", llmActive[1])
	}
}

func TestApplyCompactionMarksRetainedRawSuffixHiddenFromDisplay(t *testing.T) {
	full := []Message{
		*NewMessage("s", core.UserText("old user"), 0),
		*NewMessage("s", core.AssistantText("old assistant"), 1),
		*NewMessage("s", core.UserText("recent user"), 2),
		*NewMessage("s", core.AssistantText("recent assistant"), 3),
	}
	result := &engine.CompactionResult{NewMessages: []core.Message{
		core.UserText("[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>"),
		core.UserText("recent user"),
		core.AssistantText("recent assistant"),
	}}

	updated, activeStart, _, err := ApplyCompaction(context.Background(), nil, nil, full, result)
	if err != nil {
		t.Fatalf("ApplyCompaction: %v", err)
	}
	if activeStart != len(full) {
		t.Fatalf("activeStart = %d, want %d at compacted summary", activeStart, len(full))
	}
	got := messageTexts(updated)
	want := []string{"old user", "old assistant", "recent user", "recent assistant", "[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>", "recent user", "recent assistant"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("updated texts = %#v, want %#v", got, want)
	}
	if updated[2].CompactionTail || updated[3].CompactionTail || updated[4].CompactionTail {
		t.Fatalf("pre-compaction rows and summary should remain visible: %#v", updated)
	}
	if !updated[5].CompactionTail || !updated[6].CompactionTail {
		t.Fatalf("retained raw suffix should be marked hidden from display: %#v", updated[5:])
	}
}

func TestLoadScrollbackWithBoundaryMarksRetainedRawSuffixHiddenFromDisplay(t *testing.T) {
	ctx := context.Background()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	for _, msg := range []core.Message{
		core.UserText("recent user"),
		core.AssistantText("recent assistant"),
	} {
		if err := store.AddMessage(ctx, sess.ID, NewMessage(sess.ID, msg, -1)); err != nil {
			t.Fatalf("AddMessage recent: %v", err)
		}
	}
	if err := store.CompactMessages(ctx, sess.ID, []Message{
		*NewMessage(sess.ID, core.UserText("[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>"), -1),
		*NewMessage(sess.ID, core.AssistantText("I've reviewed the context summary. I'll continue from where we left off."), -1),
		*NewMessage(sess.ID, core.UserText("recent user"), -1),
		*NewMessage(sess.ID, core.AssistantText("recent assistant"), -1),
	}); err != nil {
		t.Fatalf("CompactMessages: %v", err)
	}
	refreshed, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	all, idx, err := LoadScrollbackWithBoundary(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadScrollbackWithBoundary: %v", err)
	}
	got := messageTexts(all)
	want := []string{"system", "old user", "old assistant", "recent user", "recent assistant", "[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>", "I've reviewed the context summary. I'll continue from where we left off.", "recent user", "recent assistant"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("scrollback texts = %#v, want %#v", got, want)
	}
	if idx != 5 {
		t.Fatalf("idx = %d, want 5 at compacted summary", idx)
	}
	if all[3].CompactionTail || all[4].CompactionTail || all[5].CompactionTail {
		t.Fatalf("pre-compaction retained rows and summary should remain visible: %#v", all)
	}
	if !all[6].CompactionTail || !all[7].CompactionTail || !all[8].CompactionTail {
		t.Fatalf("post-compaction ack/tail rows should be hidden from display: %#v", all[6:])
	}

	persisted, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages after backfill: %v", err)
	}
	if !persisted[6].CompactionTail || !persisted[7].CompactionTail || !persisted[8].CompactionTail {
		t.Fatalf("legacy compaction tail hints were not persisted: %#v", persisted[6:])
	}

	active, err := LoadActiveMessages(ctx, store, refreshed)
	if err != nil {
		t.Fatalf("LoadActiveMessages: %v", err)
	}
	if len(active) != 4 || active[2].TextContent != "recent user" || active[3].TextContent != "recent assistant" {
		t.Fatalf("active messages = %#v, want compacted summary/ack plus retained raw suffix", active)
	}
}

func TestMarkCompactionDisplayTailsPersistsSyntheticAckWhenTailAlreadyMarked(t *testing.T) {
	summary := *NewMessage("s", core.UserText("[Context Compaction]\n\n<SUMMARY_AND_NEXT_ACTIONS>\ncontinue\n</SUMMARY_AND_NEXT_ACTIONS>"), 0)
	summary.ID = 1
	ack := *NewMessage("s", core.AssistantText("I've reviewed the context summary. I'll continue from where we left off."), 1)
	ack.ID = 2
	tail := *NewMessage("s", core.UserText("recent user"), 2)
	tail.ID = 3
	tail.CompactionTail = true
	messages := []Message{summary, ack, tail}

	marked, ids := markCompactionDisplayTailsForPersistence(messages)
	if !marked[1].CompactionTail {
		t.Fatalf("synthetic ack should be hidden when following tail row is already marked: %#v", marked)
	}
	if len(ids) != 1 || ids[0] != 2 {
		t.Fatalf("persisted IDs = %#v, want only synthetic ack ID 2", ids)
	}
}

func messageTexts(messages []Message) []string {
	out := make([]string, len(messages))
	for i, msg := range messages {
		out[i] = msg.TextContent
	}
	return out
}

type failingAfterCompactStore struct {
	Store
	failUpdateContext bool
	failGet           bool
}

func (s failingAfterCompactStore) UpdateContextEstimate(ctx context.Context, id string, lastTotalTokens, lastMessageCount, window int) error {
	if s.failUpdateContext {
		return errors.New("forced context estimate failure")
	}
	return s.Store.UpdateContextEstimate(ctx, id, lastTotalTokens, lastMessageCount, window)
}

func (s failingAfterCompactStore) Get(ctx context.Context, id string) (*Session, error) {
	if s.failGet {
		return nil, errors.New("forced get failure")
	}
	return s.Store.Get(ctx, id)
}

func TestApplyCompactionReturnsUpdatedStateAfterBestEffortFailures(t *testing.T) {
	ctx := context.Background()
	base := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, base)
	full, err := base.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatalf("GetMessages: %v", err)
	}
	store := failingAfterCompactStore{Store: base, failUpdateContext: true, failGet: true}

	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("compact summary"), core.AssistantText("ack")}}
	updated, activeStart, refreshed, err := ApplyCompaction(ctx, store, sess, full, result)
	if err != nil {
		t.Fatalf("ApplyCompaction returned error after CompactMessages succeeded: %v", err)
	}
	if activeStart != len(full) || len(updated) != len(full)+2 {
		t.Fatalf("updated state = len %d activeStart %d, want len %d activeStart %d", len(updated), activeStart, len(full)+2, len(full))
	}
	if refreshed == nil || refreshed.ID != sess.ID || refreshed.CacheRoutingID == "" || refreshed.CacheRoutingID != result.CacheRoutingID {
		t.Fatalf("refresh fallback = %#v, want session %q with compaction routing ID %q", refreshed, sess.ID, result.CacheRoutingID)
	}
	stored, err := base.Get(ctx, sess.ID)
	if err != nil {
		t.Fatalf("base Get: %v", err)
	}
	if stored.CompactionSeq < 0 || stored.CompactionCount != 1 {
		t.Fatalf("stored compaction metadata = seq %d count %d, want compacted", stored.CompactionSeq, stored.CompactionCount)
	}
}

func TestLLMActiveMessagesExcludesPreBoundary(t *testing.T) {
	messages := []Message{
		*NewMessage("s", core.UserText("old user"), 0),
		*NewMessage("s", core.AssistantText("old assistant"), 1),
		*NewMessage("s", core.UserText("summary"), 2),
		*NewMessage("s", core.AssistantText("ack"), 3),
	}
	llmMsgs := LLMActiveMessages(messages, 2, "system")
	joined := ""
	for _, msg := range llmMsgs {
		for _, part := range msg.Parts {
			joined += part.Text + "\n"
		}
	}
	if strings.Contains(joined, "old user") || strings.Contains(joined, "old assistant") {
		t.Fatalf("LLMActiveMessages leaked pre-boundary rows: %q", joined)
	}
	if !strings.Contains(joined, "summary") || !strings.Contains(joined, "ack") {
		t.Fatalf("LLMActiveMessages missing active rows: %q", joined)
	}
}

// After a soft compaction the saved history ends with a prompt of the engine.
// The model must get it again with the next message, and nobody else see it.
func TestContinuationPromptPersistsHidden(t *testing.T) {
	ctx := t.Context()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("[Context Compaction]\nsummary"), core.UserText(engine.ContextContinuationPrompt)}}
	_, _, sess, err := ApplyCompaction(ctx, store, sess, nil, result)
	if err != nil {
		t.Fatal(err)
	}
	active, err := LoadActiveMessages(ctx, store, sess)
	if err != nil {
		t.Fatal(err)
	}
	last := active[len(active)-1]
	if core.MessageText(last.ToLLMMessage()) != engine.ContextContinuationPrompt {
		t.Fatalf("saved history ends with %+v", last)
	}
	if _, visible := promptnav.PromptSnippet(last.Parts, last.TextContent, last.ClientMessageID); visible || !last.IsHiddenHarnessPrompt() || last.TextContent != "" {
		t.Fatalf("the prompt is visible: %+v", last)
	}
	_, index, err := store.(TranscriptIndexer).GetTranscriptIndex(ctx, sess.ID)
	if err != nil || slices.ContainsFunc(index, func(item TranscriptIndexItem) bool { return item.ID == last.ID }) {
		t.Fatalf("the transcript shows the prompt: %+v, %v", index, err)
	}
	if results, err := store.Search(ctx, SearchOptions{Query: "pending next step", Limit: 10}); err != nil || len(results) != 0 {
		t.Fatalf("search found the prompt: %v, %v", results, err)
	}
}

// Summaries leave out path notes and skill instructions. Each request after a
// compaction must have them, and at the same place: in the same turn, in the
// next one and after a restart. Only the terminal chat has a scrollback.
func TestApplyCompactionKeepsDeveloperContextInPlace(t *testing.T) {
	for _, tc := range []struct {
		name       string
		scrollback func(context.Context, Store, *Session) ([]Message, int, error)
	}{
		{"with scrollback", LoadScrollbackWithBoundary},
		{"without", func(context.Context, Store, *Session) ([]Message, int, error) { return nil, 0, nil }},
	} {
		t.Run(tc.name, func(t *testing.T) { testCompactionKeepsDeveloperContext(t, tc.scrollback) })
	}
}

func testCompactionKeepsDeveloperContext(t *testing.T, scrollback func(context.Context, Store, *Session) ([]Message, int, error)) {
	ctx := t.Context()
	store := newContextStateTestStore(t)
	sess := seedContextStateSession(t, ctx, store)
	add := func(rows ...*Message) {
		t.Helper()
		for _, row := range rows {
			if err := store.AddMessage(ctx, sess.ID, row); err != nil {
				t.Fatal(err)
			}
		}
	}
	skill := func(name, text string) *Message {
		return NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{
			{Type: core.PartSkillActivation, SkillActivation: &core.SkillActivationProvenance{Name: name, Origin: "user", Execution: "main"}},
			{Type: core.PartText, Text: text},
		}}, -1)
	}
	texts := func(messages []core.Message) (out []string) {
		for _, message := range messages {
			out = append(out, string(message.Role)+": "+core.MessageText(message))
		}
		return out
	}
	note := NewPathNoteMessage(sess.ID, "- Useful parser finding.", core.PathNoteProvenance{SourceSessionID: "source", AnchorMessageID: 7}, -1)
	add(note, skill("review", "Old review instructions"), NewMessage(sess.ID, core.UserText("/review"), -1), NewMessage(sess.ID, core.AssistantText("reviewed"), -1),
		skill("review", "Review instructions"), skill("explain", "Explain instructions"), NewMessage(sess.ID, core.UserText("question"), -1))

	for compaction := range 2 {
		full, _, err := scrollback(ctx, store, sess)
		if err != nil {
			t.Fatal(err)
		}
		result := &engine.CompactionResult{NewMessages: []core.Message{
			core.SystemText("system"), core.UserText("[Context Compaction]\nsummary"), core.AssistantText(engine.CompactionAckText), core.UserText("question"),
		}}
		result.Info = core.AttachCompactionInfo(result.NewMessages, engine.IsInternalCompactionSummaryText, core.CompactionInfo{AfterTokens: engine.EstimateMessageTokens(result.NewMessages)})
		if _, _, sess, err = ApplyCompaction(ctx, store, sess, full, result); err != nil {
			t.Fatal(err)
		}
		if size := engine.EstimateMessageTokens(result.NewMessages); result.Info.AfterTokens != size {
			t.Errorf("compaction %d: recorded size = %d, want %d", compaction, result.Info.AfterTokens, size)
		}
		sent := texts(result.NewMessages)
		want := []string{
			"system: system", "user: [Context Compaction]\nsummary", "assistant: " + engine.CompactionAckText,
			"developer: " + note.TextContent, "developer: Review instructions", "developer: Explain instructions", "user: question",
		}
		if !slices.Equal(sent, want) {
			t.Fatalf("compaction %d: turn goes on with\n%q, want\n%q", compaction, sent, want)
		}
		add(NewMessage(sess.ID, core.AssistantText("answer"), -1), NewMessage(sess.ID, core.UserText("question"), -1))
		for name, load := range map[string]func(context.Context, Store, *Session) ([]Message, int, error){
			"next turn": LoadScrollbackWithBoundary, "after a restart": LoadInitialScrollbackWithBoundary,
		} {
			rows, start, err := load(ctx, store, sess)
			if err != nil {
				t.Fatal(err)
			}
			if got := texts(LLMActiveMessages(rows, start, "system")); !slices.Equal(got[:len(sent)], sent) {
				t.Errorf("compaction %d, %s: changed what was sent:\n before %q\n after  %q", compaction, name, sent, got)
			}
			for _, row := range rows[start+1 : start+6] {
				if !row.CompactionTail {
					t.Errorf("copy of %q is shown again", row.TextContent)
				}
			}
		}
	}
}
