package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestServeUndoRedoFailedTurn(t *testing.T) {
	srv, store, _, _, sessionID := newServeUndoRedoTest(t)
	addServeUndoRedoMessage(t, store, sessionID, core.UserText("first"))
	answer := addServeUndoRedoMessage(t, store, sessionID, core.AssistantText("answer"))
	addServeUndoRedoMessage(t, store, sessionID, core.UserText("restore failed prompt"))
	failure := addServeUndoRedoMessage(t, store, sessionID, llm.RunErrorEventMessage(llm.RunErrorMarker{ResponseID: "resp_failed", ErrorType: "invalid_request_error", Message: "provider rejected request"}))
	state, err := store.TranscriptMutationState(context.Background(), sessionID)
	must.NoErr(t, err)
	if state.HeadID != failure.ID {
		t.Fatalf("head = %d, want error row %d", state.HeadID, failure.ID)
	}
	stale := state
	stale.HeadID = failure.ID - 1
	webtest.Status(t, requestServeUndoRedo(t, srv, sessionID, "undo", stale), http.StatusConflict, "stale head accepted")
	rr := requestServeUndoRedo(t, srv, sessionID, "undo", state)
	webtest.Status(t, rr, http.StatusOK, "undo")
	var payload struct {
		Rev      int64  `json:"rev"`
		HeadID   int64  `json:"head_id"`
		UserText string `json:"user_text"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &payload))
	if payload.HeadID != answer.ID || payload.UserText != "restore failed prompt" {
		t.Fatalf("undo payload = %#v", payload)
	}
	rr = requestServeUndoRedo(t, srv, sessionID, "redo", session.TranscriptMutationState{Rev: payload.Rev, HeadID: payload.HeadID})
	webtest.Status(t, rr, http.StatusOK, "redo")
	messages, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	must.NoErr(t, err)
	if len(messages) != 4 || messages[3].ID != failure.ID {
		t.Fatalf("redo failed to restore error row: %#v", messages)
	}
}
