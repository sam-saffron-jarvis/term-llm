package session

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSQLiteStoreUpdateMessageMovesSessionByLatestResponseActivity(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)
	first := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, CreatedAt: base}
	must.NoErr(t, store.Create(ctx, first), "Create first session")
	streaming := NewMessage(first.ID, core.AssistantText("response started first"), -1)
	streaming.CreatedAt = base.Add(time.Minute)
	must.NoErr(t, store.AddMessage(ctx, first.ID, streaming), "AddMessage first session")

	second := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat, CreatedAt: base.Add(2 * time.Minute)}
	must.NoErr(t, store.Create(ctx, second), "Create second session")
	laterStart := NewMessage(second.ID, core.AssistantText("response started later"), -1)
	laterStart.CreatedAt = base.Add(3 * time.Minute)
	must.NoErr(t, store.AddMessage(ctx, second.ID, laterStart), "AddMessage second session")

	summaries, err := store.List(ctx, ListOptions{Limit: 2, SortByActivity: true})
	must.NoErr(t, err, "List before response update")
	if len(summaries) != 2 || summaries[0].ID != second.ID {
		t.Fatalf("order before response update = %#v, want second session first", summaries)
	}

	streaming.Parts = []core.Part{{Type: core.PartText, Text: "response finished last"}}
	streaming.TextContent = "response finished last"
	must.NoErr(t, store.UpdateMessage(ctx, first.ID, streaming), "UpdateMessage first session")

	summaries, err = store.List(ctx, ListOptions{Limit: 2, SortByActivity: true})
	must.NoErr(t, err, "List after response update")
	if len(summaries) != 2 || summaries[0].ID != first.ID {
		t.Fatalf("order after response update = %#v, want first session first", summaries)
	}
	if !summaries[0].LastMessageAt.After(laterStart.CreatedAt) {
		t.Fatalf("updated response activity = %v, want after later response start %v", summaries[0].LastMessageAt, laterStart.CreatedAt)
	}
}

// TestSQLiteStoreUpdateMessageOverwrites verifies that UpdateMessage replaces
// the content of an existing row without affecting sequence or created_at.
func TestSQLiteStoreUpdateMessageOverwrites(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{
		Role:  core.RoleAssistant,
		Parts: []core.Part{{Type: core.PartText, Text: "initial draft"}},
	}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	originalID := msg.ID
	if originalID == 0 {
		t.Fatal("AddMessage did not stamp msg.ID")
	}
	originalSeq := msg.Sequence
	originalCreated := msg.CreatedAt

	// Update content in place: same ID, different parts.
	msg.Parts = []core.Part{
		{Type: core.PartText, Text: "updated draft"},
		{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call-1", Name: "some_tool"}},
	}
	msg.TextContent = "updated draft"
	must.NoErr(t, store.UpdateMessage(ctx, sess.ID, msg), "UpdateMessage")

	msgs, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message after update, got %d", len(msgs))
	}
	got := msgs[0]
	if got.ID != originalID {
		t.Errorf("msg.ID changed: got %d, want %d", got.ID, originalID)
	}
	if got.Sequence != originalSeq {
		t.Errorf("msg.Sequence changed: got %d, want %d", got.Sequence, originalSeq)
	}
	if !got.CreatedAt.Equal(originalCreated) {
		t.Errorf("msg.CreatedAt changed: got %v, want %v", got.CreatedAt, originalCreated)
	}
	if len(got.Parts) != 2 {
		t.Fatalf("updated parts count = %d, want 2", len(got.Parts))
	}
	if got.Parts[0].Text != "updated draft" {
		t.Errorf("updated text = %q, want %q", got.Parts[0].Text, "updated draft")
	}
	if got.Parts[1].Type != core.PartToolCall || got.Parts[1].ToolCall == nil || got.Parts[1].ToolCall.ID != "call-1" {
		t.Errorf("updated tool call part = %+v, want tool call with ID call-1", got.Parts[1])
	}
}

func TestSQLiteStoreUpdateMessageAdjustsVisibleMessageCountOnRoleChange(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{
		Role:  core.RoleAssistant,
		Parts: []core.Part{{Type: core.PartText, Text: "visible"}},
	}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")

	summaries, err := store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List before role change")
	if summaries[0].MessageCount != 1 {
		t.Fatalf("MessageCount before role change = %d, want 1", summaries[0].MessageCount)
	}

	msg.Role = core.RoleTool
	msg.Parts = []core.Part{{Type: core.PartText, Text: "tool result"}}
	msg.TextContent = "tool result"
	must.NoErr(t, store.UpdateMessage(ctx, sess.ID, msg), "UpdateMessage to tool")

	summaries, err = store.List(ctx, ListOptions{Limit: 5})
	must.NoErr(t, err, "List after role change")
	if summaries[0].MessageCount != 0 {
		t.Fatalf("MessageCount after role change = %d, want 0", summaries[0].MessageCount)
	}
}

func TestSQLiteStoreUpdateMessageAdjustsVisibleMessageCountOnAssistantTextChange(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := assistantToolCallOnlyMessage(sess.ID, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage tool-call-only assistant")
	assertListedMessageCount(t, store, 0)

	msg.Parts = []core.Part{{Type: core.PartText, Text: "final answer"}}
	msg.TextContent = "final answer"
	must.NoErr(t, store.UpdateMessage(ctx, sess.ID, msg), "UpdateMessage to assistant text")
	assertListedMessageCount(t, store, 1)

	msg.Parts = []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: "call-2", Name: "shell", Arguments: []byte(`{"command":"pwd"}`)}}}
	msg.TextContent = ""
	must.NoErr(t, store.UpdateMessage(ctx, sess.ID, msg), "UpdateMessage back to tool-call-only assistant")
	assertListedMessageCount(t, store, 0)
}

func TestSQLiteStoreUpdateStreamingMessageDefersFTSRewriteUntilFinalized(t *testing.T) {
	store := openTestStore(t, ":memory:")

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{
		Role:  core.RoleAssistant,
		Parts: []core.Part{{Type: core.PartText, Text: "partial"}},
	}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")

	updated := NewMessage(sess.ID, core.Message{
		Role:  core.RoleAssistant,
		Parts: []core.Part{{Type: core.PartText, Text: "partial plus final tail"}},
	}, -1)
	updated.ID = msg.ID
	updated.CreatedAt = msg.CreatedAt
	updated.Sequence = msg.Sequence

	must.NoErr(t, store.UpdateStreamingMessage(ctx, sess.ID, updated, false), "UpdateStreamingMessage snapshot")

	var rawText string
	must.NoErr(t, store.db.QueryRowContext(ctx, "SELECT COALESCE(text_content, '') FROM messages WHERE id = ?", msg.ID).Scan(&rawText), "query raw text_content after snapshot")
	if rawText != "partial" {
		t.Fatalf("raw text_content after snapshot = %q, want %q", rawText, "partial")
	}

	persisted, err := store.GetMessageByID(ctx, msg.ID)
	must.NoErr(t, err, "GetMessageByID after snapshot")
	if got := persisted.ExtractTextContent(); got != "partial plus final tail" {
		t.Fatalf("persisted parts text after snapshot = %q, want %q", got, "partial plus final tail")
	}

	results, err := store.Search(ctx, SearchOptions{Query: "tail", Limit: 5})
	must.NoErr(t, err, "Search before finalize")
	if len(results) != 0 {
		t.Fatalf("Search before finalize returned %d results, want 0", len(results))
	}

	must.NoErr(t, store.UpdateStreamingMessage(ctx, sess.ID, updated, true), "UpdateStreamingMessage finalize")
	must.NoErr(t, store.db.QueryRowContext(ctx, "SELECT COALESCE(text_content, '') FROM messages WHERE id = ?", msg.ID).Scan(&rawText), "query raw text_content after finalize")
	if rawText != "partial plus final tail" {
		t.Fatalf("raw text_content after finalize = %q, want %q", rawText, "partial plus final tail")
	}

	results, err = store.Search(ctx, SearchOptions{Query: "tail", Limit: 5})
	must.NoErr(t, err, "Search after finalize")
	if len(results) != 1 || results[0].MessageID != msg.ID {
		t.Fatalf("Search after finalize = %#v, want single result for message %d", results, msg.ID)
	}
}

// TestSQLiteStoreUpdateMessageReturnsErrNotFound verifies that UpdateMessage
// targeting a missing row returns ErrNotFound (used for the
// compaction-race fallback path in the upsert callback).
func TestSQLiteStoreUpdateMessageReturnsErrNotFound(t *testing.T) {
	store, err := NewSQLiteStore(Config{Enabled: true, Path: ":memory:"})
	must.NoErr(t, err, "NewSQLiteStore")
	defer store.Close()

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	// Never-persisted ID.
	ghost := &Message{
		ID:        99999,
		SessionID: sess.ID,
		Role:      core.RoleAssistant,
		Parts:     []core.Part{{Type: core.PartText, Text: "ghost"}},
	}
	err = store.UpdateMessage(ctx, sess.ID, ghost)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateMessage on missing ID: got %v, want ErrNotFound", err)
	}

	// Persisted row, but wrong session ID.
	msg := NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "real"}}}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	err = store.UpdateMessage(ctx, "non-existent-session-id", msg)
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("UpdateMessage on wrong session: got %v, want ErrNotFound", err)
	}
}

// TestSQLiteStoreUpdateMessageConcurrent verifies that UpdateMessage is safe
// under concurrent access. retryOnBusy wraps the operation, so contention
// should resolve to successful updates rather than SQLITE_BUSY failures.
func TestSQLiteStoreUpdateMessageConcurrent(t *testing.T) {
	store := newTestStore(t)

	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "test", Model: "test-model", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess), "Create")

	msg := NewMessage(sess.ID, core.Message{
		Role:  core.RoleAssistant,
		Parts: []core.Part{{Type: core.PartText, Text: "seed"}},
	}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")

	const workers = 8
	const iterations = 10

	var wg sync.WaitGroup
	errs := make(chan error, workers*iterations)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				update := &Message{
					ID:        msg.ID,
					SessionID: sess.ID,
					Role:      core.RoleAssistant,
					Parts:     []core.Part{{Type: core.PartText, Text: "concurrent"}},
				}
				if err := store.UpdateMessage(ctx, sess.ID, update); err != nil {
					errs <- err
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)

	for err := range errs {
		// Any non-ErrNotFound error (including SQLITE_BUSY escaping) is a
		// regression — retryOnBusy should absorb contention.
		t.Errorf("concurrent UpdateMessage error: %v", err)
	}

	msgs, err := store.GetMessages(ctx, sess.ID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message after concurrent updates, got %d", len(msgs))
	}
	if msgs[0].Parts[0].Text != "concurrent" {
		t.Errorf("final text = %q, want %q", msgs[0].Parts[0].Text, "concurrent")
	}
}
