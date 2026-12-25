package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const compactedTranscriptSummary = "[Context Compaction]\nsummary"

// newCompactedTranscript saves a conversation whose compaction keeps hidden
// copies of more turns than the startup window holds, then one later reply.
func newCompactedTranscript(t *testing.T, turns int) (*serveServer, *session.Session) {
	t.Helper()
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	add := func(message core.Message) {
		t.Helper()
		must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, message, -1)), "AddMessage")
	}
	compacted := []session.Message{*session.NewMessage(sess.ID, core.UserText(compactedTranscriptSummary), -1)}
	for i := range turns {
		for _, message := range []core.Message{core.UserText(fmt.Sprintf("question-%02d", i)), core.AssistantText(fmt.Sprintf("answer-%02d", i))} {
			add(message)
			hidden := session.NewMessage(sess.ID, message, -1)
			hidden.CompactionTail = true
			compacted = append(compacted, *hidden)
		}
	}
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, compacted), "CompactMessages")
	add(core.AssistantText("after the compaction"))
	return srv, sess
}

func splitCompactedBodies(t *testing.T, messages []sessionMessageEntry) (visible []string, hidden int) {
	t.Helper()
	for _, message := range messages {
		if message.CompactionTail {
			hidden++
			continue
		}
		if len(message.Parts) == 0 {
			t.Fatalf("visible row %d has no body", message.Sequence)
		}
		visible = append(visible, message.Parts[0].Text)
	}
	return visible, hidden
}

func TestTranscriptStartupWindowCountsOnlyVisibleTurns(t *testing.T) {
	const turns = transcriptStartupViewportTurns + 3
	srv, sess := newCompactedTranscript(t, turns)

	sideload, err := srv.selectedTranscriptStartupSideload(context.Background(), sess.ID)
	if err != nil || sideload == nil {
		t.Fatalf("startup sideload = %v, %v", sideload, err)
	}
	// The compaction and the reply after it are one turn of the window.
	var want []string
	for i := turns - (transcriptStartupViewportTurns - 1); i < turns; i++ {
		want = append(want, fmt.Sprintf("question-%02d", i), fmt.Sprintf("answer-%02d", i))
	}
	want = append(want, compactedTranscriptSummary, "after the compaction")
	visible, hidden := splitCompactedBodies(t, sideload.Bodies.Messages)
	if !slices.Equal(visible, want) {
		t.Fatalf("startup window shows\n got %q\nwant %q", visible, want)
	}
	// One flagged copy tells clients the server marked them; the rest are dead weight.
	if hidden != 1 {
		t.Fatalf("startup window carries %d hidden copies, want 1", hidden)
	}
}

func TestTranscriptBodiesLoadCompactionTurnWithoutItsHiddenCopies(t *testing.T) {
	srv, sess := newCompactedTranscript(t, 4)
	sideload, err := srv.selectedTranscriptStartupSideload(context.Background(), sess.ID)
	if err != nil || sideload == nil {
		t.Fatalf("startup sideload = %v, %v", sideload, err)
	}
	summary := slices.IndexFunc(sideload.Bodies.Messages, func(message sessionMessageEntry) bool {
		return !message.CompactionTail && message.Parts[0].Text == compactedTranscriptSummary
	})
	if summary < 0 {
		t.Fatal("startup window is missing the compaction")
	}

	// A page can hold the compaction and turns that are not next to it.
	ids := fmt.Sprintf("%d,%d", sideload.Bodies.Messages[0].ID, sideload.Bodies.Messages[summary].ID)
	rec := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+ids, nil))
	webtest.Status(t, rec, http.StatusOK, "bodies")
	var bodies transcriptBodiesResponse
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &bodies))
	visible, hidden := splitCompactedBodies(t, bodies.Messages)
	want := []string{"question-00", "answer-00", compactedTranscriptSummary, "after the compaction"}
	if !slices.Equal(visible, want) || hidden != 1 {
		t.Fatalf("page = %q with %d hidden copies, want %q with 1", visible, hidden, want)
	}
}
