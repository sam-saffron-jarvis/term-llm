package transcript

import (
	"context"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

// rowStore has no batch capability and rejects the row at failAt.
type rowStore struct {
	session.NoopStore
	failAt    int
	added     []core.Role
	userTurns int
}

func (s *rowStore) AddMessage(_ context.Context, _ string, msg *session.Message) error {
	if len(s.added) == s.failAt {
		return errors.New("disk full")
	}
	s.added = append(s.added, msg.Role)
	return nil
}

func (s *rowStore) IncrementUserTurns(context.Context, string) error {
	s.userTurns++
	return nil
}

func turnRows(sessionID string) []*session.Message {
	return []*session.Message{
		session.NewMessage(sessionID, core.SystemText("be brief"), -1),
		session.NewMessage(sessionID, core.UserText("question"), -1),
	}
}

func TestAppendTurnInputWithoutBatchStopsAtTheFirstUnstoredRow(t *testing.T) {
	store := &rowStore{failAt: 1}
	if err := AppendTurnInput(context.Background(), store, "s", turnRows("s")...); err == nil {
		t.Fatal("AppendTurnInput reported success although the user row was not stored")
	}
	if store.userTurns != 0 || len(store.added) != 1 {
		t.Fatalf("added %v with %d user turns, want only the system row and no turn", store.added, store.userTurns)
	}

	store = &rowStore{failAt: -1}
	must.NoErr(t, AppendTurnInput(context.Background(), store, "s", turnRows("s")...))
	if store.userTurns != 1 || len(store.added) != 2 {
		t.Fatalf("added %v with %d user turns, want both rows and one turn", store.added, store.userTurns)
	}
}

// A store with batch capability commits a turn's rows together and counts the
// user turn in the same transaction.
func TestAppendTurnInputCommitsBatchesTogether(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(ctx, sess))
	rows := turnRows(sess.ID)
	must.NoErr(t, AppendTurnInput(ctx, store, sess.ID, rows...))
	if rows[0].ID == 0 || rows[1].ID <= rows[0].ID {
		t.Fatalf("row IDs = %d, %d, want both assigned in order", rows[0].ID, rows[1].ID)
	}
	stored, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if stored.UserTurns != 1 {
		t.Fatalf("user turns = %d, want 1", stored.UserTurns)
	}
}

func TestDiscardPendingAssistantPreservesDurableMetadataAndSkipsNonAssistant(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", CompactionSeq: -1}
	must.NoErr(t, store.Create(ctx, sess))
	_ = store.ReplaceMessages(ctx, sess.ID, []session.Message{*session.NewMessage(sess.ID, core.UserText("archived"), 0)})
	retained := *session.NewMessage(sess.ID, core.UserText("retained"), -1)
	retained.CompactionTail, retained.AuthorID = true, "author-1"
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []session.Message{*session.NewMessage(sess.ID, core.UserText("[Context Compaction]\nsummary"), -1), retained}))
	user := session.NewMessage(sess.ID, core.UserText("new user"), -1)
	partial := session.NewMessage(sess.ID, core.AssistantText("partial"), -1)
	must.NoErr(t, AppendTurnInput(ctx, store, sess.ID, user, partial))

	if removed, err := DiscardPendingAssistant(ctx, store, sess.ID, user.ID, nil); err != nil || removed {
		t.Fatalf("non-assistant row discarded: removed=%t err=%v", removed, err)
	}
	if removed, err := DiscardPendingAssistant(ctx, store, sess.ID, 999999, nil); err != nil || removed {
		t.Fatalf("missing ID returned removed=%t err=%v", removed, err)
	}
	if removed, err := DiscardPendingAssistant(ctx, store, sess.ID, partial.ID, nil); err != nil || !removed {
		t.Fatalf("DiscardPendingAssistant() = (%t, %v), want (true, nil)", removed, err)
	}
	sess, _ = store.Get(ctx, sess.ID)
	active, err := session.LoadActiveMessages(ctx, store, sess)
	if err != nil || len(active) != 3 || !active[1].CompactionTail || active[1].AuthorID != "author-1" || active[2].ID != user.ID {
		t.Fatalf("active after discard = %+v, err=%v", active, err)
	}
}
