package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

type countingPromptNavStore struct {
	session.Store
	indexer       session.TranscriptIndexer
	promptTurn    session.TranscriptPromptTurnReader
	prompts       session.TranscriptPromptReader
	snapshotCalls int
	turnCalls     int
}

func (s *countingPromptNavStore) GetTranscriptIndex(ctx context.Context, sessionID string) (int64, []session.TranscriptIndexItem, error) {
	return s.indexer.GetTranscriptIndex(ctx, sessionID)
}

func (s *countingPromptNavStore) GetTranscriptSnapshot(ctx context.Context, sessionID string) (session.TranscriptSnapshot, error) {
	s.snapshotCalls++
	return s.indexer.GetTranscriptSnapshot(ctx, sessionID)
}

func (s *countingPromptNavStore) GetMessagesByTranscriptRanges(ctx context.Context, sessionID string, ranges []session.TranscriptRange) (int64, []session.Message, error) {
	return s.indexer.GetMessagesByTranscriptRanges(ctx, sessionID, ranges)
}

func (s *countingPromptNavStore) TranscriptRev(ctx context.Context, sessionID string) (int64, error) {
	return s.indexer.TranscriptRev(ctx, sessionID)
}

func (s *countingPromptNavStore) GetTranscriptPromptTurn(ctx context.Context, sessionID string, promptID int64) (int64, []session.Message, error) {
	s.turnCalls++
	return s.promptTurn.GetTranscriptPromptTurn(ctx, sessionID, promptID)
}

func (s *countingPromptNavStore) GetTranscriptPrompts(ctx context.Context, sessionID string, query promptnav.Query) (promptnav.Page, error) {
	return s.prompts.GetTranscriptPrompts(ctx, sessionID, query)
}

type stubExtremePromptStore struct {
	session.Store
	indexer session.TranscriptIndexer
	page    promptnav.Page
	lastQ   promptnav.Query
}

func (s *stubExtremePromptStore) GetTranscriptIndex(ctx context.Context, sessionID string) (int64, []session.TranscriptIndexItem, error) {
	return s.indexer.GetTranscriptIndex(ctx, sessionID)
}

func (s *stubExtremePromptStore) GetTranscriptSnapshot(ctx context.Context, sessionID string) (session.TranscriptSnapshot, error) {
	return s.indexer.GetTranscriptSnapshot(ctx, sessionID)
}

func (s *stubExtremePromptStore) GetMessagesByTranscriptRanges(ctx context.Context, sessionID string, ranges []session.TranscriptRange) (int64, []session.Message, error) {
	return s.indexer.GetMessagesByTranscriptRanges(ctx, sessionID, ranges)
}

func (s *stubExtremePromptStore) TranscriptRev(ctx context.Context, sessionID string) (int64, error) {
	return s.indexer.TranscriptRev(ctx, sessionID)
}

func (s *stubExtremePromptStore) GetTranscriptPrompts(_ context.Context, _ string, query promptnav.Query) (promptnav.Page, error) {
	s.lastQ = query
	return s.page, nil
}

func TestHandleSessionTranscriptPrompts200AndOptInPromptJump(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()

	counting := &countingPromptNavStore{
		Store:      store,
		indexer:    store.(session.TranscriptIndexer),
		promptTurn: store.(session.TranscriptPromptTurnReader),
		prompts:    store.(session.TranscriptPromptReader),
	}
	srv.store = counting

	var firstPromptID, secondPromptID int64
	for i := 1; i <= 200; i++ {
		user := session.NewMessage(sess.ID, core.UserText(fmt.Sprintf("User prompt %03d", i)), -1)
		if err := store.AddMessage(ctx, sess.ID, user); err != nil {
			t.Fatalf("AddMessage user %d: %v", i, err)
		}
		if i == 1 {
			firstPromptID = user.ID
		}
		if i == 2 {
			secondPromptID = user.ID
		}
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.AssistantText(fmt.Sprintf("Reply %03d", i)), -1)); err != nil {
			t.Fatalf("AddMessage assistant %d: %v", i, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts", nil)
	rr := httptest.NewRecorder()
	srv.handleSessionByID(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("prompts status=%d body=%s", rr.Code, rr.Body.String())
	}
	var resp wire.TranscriptPromptsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode prompts: %v", err)
	}
	if !resp.TotalExact || resp.Total == nil || *resp.Total != 200 || resp.Omitted == nil || *resp.Omitted != 0 || resp.HasMore {
		t.Fatalf("unexpected 200-prompt summary: %+v", resp)
	}
	if len(resp.Prompts) != 200 || resp.Prompts[0].ID != firstPromptID || *resp.Prompts[0].Ordinal != 1 || *resp.Prompts[199].Ordinal != 200 {
		t.Fatalf("unexpected 200-prompt entries: len=%d first=%+v last=%+v", len(resp.Prompts), resp.Prompts[0], resp.Prompts[len(resp.Prompts)-1])
	}
	if got := rr.Header().Get("X-Transcript-Rev"); got != strconv.FormatInt(resp.Rev, 10) {
		t.Fatalf("X-Transcript-Rev=%q, want %d", got, resp.Rev)
	}

	// ETag 304 support.
	etagReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts", nil)
	etagReq.Header.Set("If-None-Match", rr.Header().Get("ETag"))
	etagRec := httptest.NewRecorder()
	srv.handleSessionByID(etagRec, etagReq)
	if etagRec.Code != http.StatusNotModified {
		t.Fatalf("If-None-Match status=%d, want 304", etagRec.Code)
	}

	// Opt-in single prompt jump (?prompt=1) loads ONLY turn #1 without GetTranscriptSnapshot.
	jumpReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(firstPromptID, 10)+"&prompt=1", nil)
	jumpRec := httptest.NewRecorder()
	srv.handleSessionByID(jumpRec, jumpReq)
	if jumpRec.Code != http.StatusOK {
		t.Fatalf("jump bodies status=%d body=%s", jumpRec.Code, jumpRec.Body.String())
	}
	var bodies transcriptBodiesResponse
	if err := json.Unmarshal(jumpRec.Body.Bytes(), &bodies); err != nil {
		t.Fatalf("decode bodies: %v", err)
	}
	if bodies.Rev != resp.Rev || len(bodies.Messages) != 2 || bodies.Messages[0].ID != firstPromptID {
		t.Fatalf("jump bodies = rev %d len %d first=%+v", bodies.Rev, len(bodies.Messages), bodies.Messages)
	}
	if counting.snapshotCalls != 0 || counting.turnCalls != 1 {
		t.Fatalf("snapshotCalls=%d turnCalls=%d, want 0 and 1", counting.snapshotCalls, counting.turnCalls)
	}

	// Normal /transcript/bodies (without prompt=1) preserves the original snapshot path verbatim.
	normalReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(firstPromptID, 10)+","+strconv.FormatInt(secondPromptID, 10), nil)
	normalRec := httptest.NewRecorder()
	srv.handleSessionByID(normalRec, normalReq)
	if normalRec.Code != http.StatusOK {
		t.Fatalf("normal bodies status=%d body=%s", normalRec.Code, normalRec.Body.String())
	}
	if counting.snapshotCalls != 1 || counting.turnCalls != 1 {
		t.Fatalf("after normal bodies: snapshotCalls=%d turnCalls=%d, want 1 and 1", counting.snapshotCalls, counting.turnCalls)
	}

	// prompt=1 rejects multiple IDs and invalid prompt flag.
	multiRec := httptest.NewRecorder()
	srv.handleSessionByID(multiRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(firstPromptID, 10)+","+strconv.FormatInt(secondPromptID, 10)+"&prompt=1", nil))
	if multiRec.Code != http.StatusBadRequest {
		t.Fatalf("multi-id prompt=1 status=%d, want 400", multiRec.Code)
	}
	badFlagRec := httptest.NewRecorder()
	srv.handleSessionByID(badFlagRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(firstPromptID, 10)+"&prompt=nope", nil))
	if badFlagRec.Code != http.StatusBadRequest {
		t.Fatalf("bad prompt flag status=%d, want 400", badFlagRec.Code)
	}
}

func TestHandleSessionTranscriptPromptsValidationExtremeLimitsAndAuth(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)

	// Full httpHandler enforces the exact same auth middleware on /transcript/prompts
	// and /transcript/bodies?prompt=1 as on existing /transcript endpoints.
	srv.cfg.requireAuth = true
	srv.cfg.token = "secret-token"
	handler := srv.httpHandler()
	for _, path := range []string{
		"/v1/sessions/" + sess.ID + "/transcript/prompts",
		"/v1/sessions/" + sess.ID + "/transcript/bodies?ids=1&prompt=1",
	} {
		unauthRec := httptest.NewRecorder()
		handler.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, path, nil))
		if unauthRec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s status=%d, want 401", path, unauthRec.Code)
		}
		authedReq := httptest.NewRequest(http.MethodGet, path, nil)
		authedReq.Header.Set("Authorization", "Bearer secret-token")
		authedRec := httptest.NewRecorder()
		handler.ServeHTTP(authedRec, authedReq)
		if authedRec.Code != http.StatusOK {
			t.Fatalf("authenticated %s status=%d body=%s, want 200", path, authedRec.Code, authedRec.Body.String())
		}
	}
	srv.cfg.requireAuth = false
	srv.cfg.token = ""

	postRec := httptest.NewRecorder()
	srv.handleSessionByID(postRec, httptest.NewRequest(http.MethodPost, "/v1/sessions/"+sess.ID+"/transcript/prompts", nil))
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status=%d, want 405", postRec.Code)
	}

	for _, query := range []string{"limit=0", "limit=-5", "limit=abc", "before=0", "after=-1", "before=1&after=2"} {
		rec := httptest.NewRecorder()
		srv.handleSessionByID(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts?"+query, nil))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("query %q status=%d, want 400", query, rec.Code)
		}
	}

	staleRec := httptest.NewRecorder()
	srv.handleSessionByID(staleRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts?before=999999", nil))
	if staleRec.Code != http.StatusConflict {
		t.Fatalf("stale cursor status=%d, want 409", staleRec.Code)
	}

	// Oversized prompts leave the list available; only direct jumps return 413.
	bigPrompt := session.NewMessage(sess.ID, core.UserText(strings.Repeat("x", 400)), -1)
	if err := store.AddMessage(context.Background(), sess.ID, bigPrompt); err != nil {
		t.Fatal(err)
	}
	origSingle := promptnav.SinglePromptMaxBytes
	origJumpBytes := promptnav.JumpMaxDecodedBytes
	promptnav.SinglePromptMaxBytes = 100
	promptnav.JumpMaxDecodedBytes = 100
	t.Cleanup(func() {
		promptnav.SinglePromptMaxBytes = origSingle
		promptnav.JumpMaxDecodedBytes = origJumpBytes
	})
	tooBigPromptRec := httptest.NewRecorder()
	srv.handleSessionByID(tooBigPromptRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts", nil))
	if tooBigPromptRec.Code != http.StatusOK || !strings.Contains(tooBigPromptRec.Body.String(), `"total_exact":false`) {
		t.Fatalf("oversized prompt status=%d, want 200 with inexact count", tooBigPromptRec.Code)
	}
	tooBigTurnRec := httptest.NewRecorder()
	srv.handleSessionByID(tooBigTurnRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(bigPrompt.ID, 10)+"&prompt=1", nil))
	if tooBigTurnRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized turn status=%d, want 413", tooBigTurnRec.Code)
	}
	promptnav.SinglePromptMaxBytes = origSingle
	promptnav.JumpMaxDecodedBytes = origJumpBytes

	// Simulated 10,000,000-prompt session with exact global total and bounded 200-item page.
	total := int64(10_000_000)
	omitted := int64(9_999_800)
	items := make([]promptnav.Item, 200)
	now := time.Now().UTC()
	for i := range items {
		ord := int64(9_999_801 + i)
		items[i] = promptnav.Item{
			ID:        ord * 2,
			Seq:       int(ord * 2),
			Ordinal:   &ord,
			Snippet:   fmt.Sprintf("Extreme prompt %d", ord),
			CreatedAt: now,
		}
	}
	extreme := &stubExtremePromptStore{
		Store:   store,
		indexer: store.(session.TranscriptIndexer),
		page: promptnav.Page{
			Rev:           42,
			Prompts:       items,
			Total:         &total,
			TotalExact:    true,
			Omitted:       &omitted,
			HasMore:       true,
			HasMoreBefore: true,
			NextBefore:    items[0].ID,
		},
	}
	extremeSrv := &serveServer{store: extreme}
	rec := httptest.NewRecorder()
	extremeSrv.handleSessionByID(rec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts?limit=10000000", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("extreme status=%d body=%s", rec.Code, rec.Body.String())
	}
	if extreme.lastQ.Limit != promptnav.MaxLimit {
		t.Fatalf("clamped limit=%d, want %d", extreme.lastQ.Limit, promptnav.MaxLimit)
	}
	var resp wire.TranscriptPromptsResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode extreme: %v", err)
	}
	if !resp.TotalExact || resp.Total == nil || *resp.Total != 10_000_000 || resp.Omitted == nil || *resp.Omitted != 9_999_800 {
		t.Fatalf("extreme counts=%+v", resp)
	}

	// Uncounted extreme page must serialize total/omitted/ordinal as null.
	extreme.page = promptnav.Page{
		Rev:           43,
		Prompts:       []promptnav.Item{{ID: 99, Seq: 99, Snippet: "latest", CreatedAt: now}},
		TotalExact:    false,
		HasMore:       true,
		HasMoreBefore: true,
		NextBefore:    99,
	}
	uncRec := httptest.NewRecorder()
	extremeSrv.handleSessionByID(uncRec, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/prompts", nil))
	if uncRec.Code != http.StatusOK {
		t.Fatalf("uncounted status=%d body=%s", uncRec.Code, uncRec.Body.String())
	}
	var raw map[string]any
	if err := json.Unmarshal(uncRec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	if raw["total"] != nil || raw["omitted"] != nil || raw["total_exact"] != false || raw["has_more"] != true {
		t.Fatalf("uncounted JSON should have null total/omitted and total_exact=false, got: %s", uncRec.Body.String())
	}

	// Unsupported store returns 501 for both /transcript/prompts and /transcript/bodies?prompt=1 (no fallback scan).
	unsupportedSrv := &serveServer{store: capabilitylessTranscriptStore{Store: store}}
	for _, path := range []string{
		"/v1/sessions/" + sess.ID + "/transcript/prompts",
		"/v1/sessions/" + sess.ID + "/transcript/bodies?ids=1&prompt=1",
	} {
		unsupRec := httptest.NewRecorder()
		unsupportedSrv.handleSessionByID(unsupRec, httptest.NewRequest(http.MethodGet, path, nil))
		if unsupRec.Code != http.StatusNotImplemented {
			t.Fatalf("unsupported store %s status=%d, want 501", path, unsupRec.Code)
		}
	}
}
