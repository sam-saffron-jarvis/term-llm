package serve

import (
	"context"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestFailureReconciliationRetriesIncrementalWrites(t *testing.T) {
	for _, mode := range []string{"input and output", "partial initial append", "pending output", "assistant update"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			_, store := newServeProjectTestServer(t)
			sess := &session.Session{ID: session.NewID(), Mode: session.ModeChat}
			must.NoErr(t, store.Create(ctx, sess))
			base := []core.Message{core.UserText("old question"), core.AssistantText("old answer")}
			for _, msg := range base {
				must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, -1)))
			}
			prefix, err := store.GetMessages(ctx, sess.ID, 0, 0)
			must.NoErr(t, err)
			rt := &serveRuntime{store: store}
			input := []core.Message{core.UserText("new question")}
			if mode == "partial initial append" {
				input = append([]core.Message{serveRuntimeTextMessage(core.RoleDeveloper, "new instructions")}, input...)
			}
			p := newServeRunPersistence(rt, sess.ID, 1, serveRunSpec{stateful: true, persisted: true}, base, input, false, "")
			p.produced = []core.Message{core.AssistantText("partial output")}
			if mode == "pending output" || mode == "assistant update" {
				p.initialPersisted = true
				for _, msg := range input {
					must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, -1)))
				}
			}
			if mode == "partial initial append" {
				must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, input[0], -1)))
				p.initialAppendedIdx = 1
			}
			var assistantID int64
			if mode == "assistant update" {
				msg := session.NewMessage(sess.ID, core.AssistantText("partial"), -1)
				must.NoErr(t, store.AddMessage(ctx, sess.ID, msg))
				assistantID = msg.ID
				p.pendingAssistantIdx = 0
				p.pendingAssistantMsgID = msg.ID
				p.lastAppendedIdx = 1
				p.assistantSnapshotDirty = true
				p.assistantSnapshotNeedsReconcile = true
			}
			p.reconcileFailure(ctx, ctx, errors.New("stream failed"), "", func() {})
			stored, err := store.GetMessages(ctx, sess.ID, 0, 0)
			must.NoErr(t, err)
			assertDurableMessagePrefix(t, prefix, stored)
			if len(stored) != len(base)+len(input)+1 {
				t.Fatalf("recovery duplicated or dropped messages: %+v", stored)
			}
			last := stored[len(stored)-1]
			if last.Role != core.RoleAssistant || last.TextContent != "partial output" {
				t.Fatalf("partial assistant was not recovered: %+v", last)
			}
			if assistantID != 0 && last.ID != assistantID {
				t.Fatalf("assistant upsert changed durable identity %d -> %d", assistantID, last.ID)
			}
		})
	}
}
