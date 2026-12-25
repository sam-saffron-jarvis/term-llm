package session

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPendingAssistantCompactionIsAtomic(t *testing.T) {
	db := newTestStore(t)
	ctx := t.Context()
	const id = "active"
	must.NoErr(t, db.Create(ctx, &Session{ID: id}))
	appendMessage := func(m core.Message) int64 {
		t.Helper()
		r := NewMessage(id, m, -1)
		must.NoErr(t, db.AddMessage(ctx, id, r))
		return r.ID
	}
	appendMessage(core.UserText("opening request"))
	pending := appendMessage(core.AssistantText("partial"))
	carry, ok := WithPendingAssistant(ctx, NewLoggingStore(db, nil), id, pending)
	if !ok {
		t.Fatal("no carry")
	}
	summary := *NewMessage(id, core.UserText("[Context Compaction]\nbrief"), -1)
	tail := *NewMessage(id, core.UserText("opening request"), -1)
	tail.CompactionTail = true
	must.NoErr(t, db.CompactMessages(carry, id, []Message{summary, tail}))
	full, err := db.GetMessages(ctx, id, 0, 0)
	if err != nil || len(full) != 4 || full[3].ID != pending || full[3].Sequence != 3 || !full[2].CompactionTail {
		t.Fatalf("carry: %+v %v", full, err)
	}
	m := NewMessage(id, core.AssistantText("final"), -1)
	m.ID = pending
	must.NoErr(t, db.UpdateMessage(ctx, id, m))
	appendMessage(core.UserText("newer request"))
	if err := db.CompactMessages(carry, id, []Message{summary}); err == nil {
		t.Fatal("moved a row past a concurrent append")
	}
	sess, err := db.Get(ctx, id)
	if err != nil || sess.CompactionCount != 1 || sess.CompactionSeq != 1 {
		t.Fatalf("boundary: %+v %v", sess, err)
	}
	active, err := LoadActiveMessages(ctx, db, sess)
	if err != nil || len(active) != 4 || active[2].TextContent != "final" || active[3].TextContent != "newer request" {
		t.Fatalf("rollback: %+v %v", active, err)
	}
}
