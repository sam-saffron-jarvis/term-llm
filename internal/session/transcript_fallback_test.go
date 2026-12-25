package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestFallbackTranscriptIndexerProvidesMonotonicCoherentContract(t *testing.T) {
	store, sess := newTranscriptTestStore(t)
	ctx := context.Background()
	adapter := NewFallbackTranscriptIndexer(store)

	user := NewMessage(sess.ID, core.Message{
		Role:            core.RoleUser,
		Parts:           core.UserText("hello").Parts,
		ClientMessageID: "client-fallback",
	}, -1)
	must.NoErr(t, store.AddMessage(ctx, sess.ID, user))
	first, err := adapter.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	if first.Rev <= 0 || len(first.Items) != 1 || first.Items[0].ClientMessageID != "client-fallback" {
		t.Fatalf("first fallback snapshot = %#v", first)
	}

	assistant := NewMessage(sess.ID, core.AssistantText("answer"), -1)
	assistant.ClientMessageID = "must-not-leak"
	must.NoErr(t, store.AddMessage(ctx, sess.ID, assistant))
	second, err := adapter.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err)
	if second.Rev <= first.Rev || len(second.Items) != 2 {
		t.Fatalf("second fallback snapshot = %#v, first rev=%d", second, first.Rev)
	}
	if second.Items[1].ClientMessageID != "" {
		t.Fatalf("assistant client_message_id leaked into sparse index: %#v", second.Items[1])
	}

	rev, bodies, err := adapter.GetMessagesByTranscriptRanges(ctx, sess.ID, []TranscriptRange{{
		StartSeq: second.Items[0].Seq,
		StartID:  second.Items[0].ID,
		EndSeq:   second.Items[1].Seq,
		EndID:    second.Items[1].ID,
	}})
	must.NoErr(t, err)
	if rev != second.Rev || len(bodies) != 2 {
		t.Fatalf("fallback bodies rev=%d len=%d, want rev=%d len=2", rev, len(bodies), second.Rev)
	}
}
