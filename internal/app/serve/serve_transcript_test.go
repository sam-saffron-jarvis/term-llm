package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func newTranscriptHandlerServer(t *testing.T) (*serveServer, session.Store, *session.Session) {
	t.Helper()
	return newTranscriptHandlerServerWithConfig(t, session.Config{})
}

func newTranscriptHandlerServerWithConfig(t *testing.T, cfg session.Config) (*serveServer, session.Store, *session.Session) {
	t.Helper()
	cfg.Enabled = true
	cfg.Path = filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewStore(cfg)
	must.NoErr(t, err, "NewStore")
	t.Cleanup(func() { _ = store.Close() })
	sess := &session.Session{
		ID: "sess-transcript", Provider: "mock", Model: "mock-model", Mode: session.ModeChat,
		CreatedAt: time.Now(), UpdatedAt: time.Now(), Status: session.StatusActive,
	}
	must.NoErr(t, store.Create(context.Background(), sess), "Create")
	return &serveServer{store: store}, store, sess
}

func TestHandleSessionsIncludesWorkspaceBinding(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	worktreeDir := filepath.Join(t.TempDir(), "worktrees", "feature")
	sess.CWD = worktreeDir
	sess.WorktreeDir = worktreeDir
	must.NoErr(t, store.Update(context.Background(), sess), "Update workspace binding")

	request := func(path string) struct {
		Sessions        []webSessionEntry        `json:"sessions"`
		SelectedSession *webSelectedSessionEntry `json:"selected_session"`
	} {
		t.Helper()
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, rr.Code, rr.Body.String())
		}
		var response struct {
			Sessions        []webSessionEntry        `json:"sessions"`
			SelectedSession *webSelectedSessionEntry `json:"selected_session"`
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return response
	}
	assertWorkspace := func(label string, entry webSessionEntry) {
		t.Helper()
		if entry.CWD != worktreeDir || entry.WorktreeDir != worktreeDir {
			t.Fatalf("%s workspace = cwd %q, worktree %q; want %q", label, entry.CWD, entry.WorktreeDir, worktreeDir)
		}
	}

	listed := request("/v1/sessions?selected_session=" + sess.ID)
	if len(listed.Sessions) != 1 || listed.SelectedSession == nil {
		t.Fatalf("listed sessions = %#v, selected = %#v", listed.Sessions, listed.SelectedSession)
	}
	assertWorkspace("summary", listed.Sessions[0])
	assertWorkspace("selected summary", listed.SelectedSession.webSessionEntry)

	selectedOnly := request("/v1/sessions?selected_only=1&selected_session=" + sess.ID)
	if len(selectedOnly.Sessions) != 0 || selectedOnly.SelectedSession == nil {
		t.Fatalf("selected-only sessions = %#v, selected = %#v", selectedOnly.Sessions, selectedOnly.SelectedSession)
	}
	assertWorkspace("selected full session", selectedOnly.SelectedSession.webSessionEntry)
}

type unversionedTranscriptStore struct {
	session.Store
	indexer session.TranscriptIndexer
}

func (s *unversionedTranscriptStore) TranscriptVersioned() bool { return false }
func (s *unversionedTranscriptStore) GetTranscriptIndex(ctx context.Context, sessionID string) (int64, []session.TranscriptIndexItem, error) {
	_, items, err := s.indexer.GetTranscriptIndex(ctx, sessionID)
	return 0, items, err
}
func (s *unversionedTranscriptStore) GetTranscriptSnapshot(ctx context.Context, sessionID string) (session.TranscriptSnapshot, error) {
	snapshot, err := s.indexer.GetTranscriptSnapshot(ctx, sessionID)
	snapshot.Rev = 0
	return snapshot, err
}
func (s *unversionedTranscriptStore) GetMessagesByTranscriptRanges(ctx context.Context, sessionID string, ranges []session.TranscriptRange) (int64, []session.Message, error) {
	_, messages, err := s.indexer.GetMessagesByTranscriptRanges(ctx, sessionID, ranges)
	return 0, messages, err
}
func (s *unversionedTranscriptStore) TranscriptRev(context.Context, string) (int64, error) {
	return 0, nil
}

func TestHandleSessionTranscriptAdaptsUnversionedStoreToSingleProtocol(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	message := session.NewMessage(sess.ID, core.UserText("legacy"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, message), "AddMessage")
	indexer, ok := store.(session.TranscriptIndexer)
	if !ok {
		t.Fatal("test store lacks transcript indexer")
	}
	srv.store = &unversionedTranscriptStore{Store: store, indexer: indexer}

	indexRec := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil))
	webtest.Status(t, indexRec, http.StatusOK, "index")
	var index transcriptResponse
	must.NoErr(t, json.Unmarshal(indexRec.Body.Bytes(), &index), "decode index")
	if index.Rev <= 0 || len(index.Rows.IDs) != 1 || index.Rows.IDs[0] != message.ID {
		t.Fatalf("fallback index=%+v", index)
	}

	bodyReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(message.ID, 10), nil)
	bodyRec := webtest.Serve(srv.handleSessionByID, bodyReq)
	webtest.Status(t, bodyRec, http.StatusOK, "bodies")
	var bodies transcriptBodiesResponse
	must.NoErr(t, json.Unmarshal(bodyRec.Body.Bytes(), &bodies), "decode bodies")
	if bodies.Rev != index.Rev || len(bodies.Messages) != 1 || bodies.Messages[0].ID != message.ID {
		t.Fatalf("bodies=%+v indexRev=%d", bodies, index.Rev)
	}
}

type capabilitylessTranscriptStore struct{ session.Store }

func TestHandleSessionTranscriptAdaptsStoreWithoutIndexerAndObservesAttachedCLIWrite(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	message := session.NewMessage(sess.ID, core.UserText("fallback"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, message))
	srv.store = &capabilitylessTranscriptStore{Store: store}

	rec := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil))
	webtest.Status(t, rec, http.StatusOK, "index")
	var index transcriptResponse
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &index))
	if index.Rev <= 0 || len(index.Rows.IDs) != 1 || index.Rows.IDs[0] != message.ID {
		t.Fatalf("fallback index=%+v", index)
	}

	bodyReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strconv.FormatInt(message.ID, 10), nil)
	bodyRec := webtest.Serve(srv.handleSessionByID, bodyReq)
	webtest.Status(t, bodyRec, http.StatusOK, "bodies")
	var bodies transcriptBodiesResponse
	must.NoErr(t, json.Unmarshal(bodyRec.Body.Bytes(), &bodies))
	if bodies.Rev != index.Rev || len(bodies.Messages) != 1 || bodies.Messages[0].ID != message.ID {
		t.Fatalf("fallback bodies=%+v indexRev=%d", bodies, index.Rev)
	}

	// Model a CLI/TUI writer mutating the same store while the browser remains
	// attached. The adapter must expose a newer revision through the same route.
	external := session.NewMessage(sess.ID, core.AssistantText("external write"), -1)
	must.NoErr(t, store.AddMessage(context.Background(), sess.ID, external))
	nextRec := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil))
	var next transcriptResponse
	must.NoErr(t, json.Unmarshal(nextRec.Body.Bytes(), &next))
	if nextRec.Code != http.StatusOK || next.Rev <= index.Rev || len(next.Rows.IDs) != 2 {
		t.Fatalf("external write was not exposed monotonically: before=%+v after=%+v", index, next)
	}
}

func TestTranscriptResponseIncludesExactActiveRunAnchor(t *testing.T) {
	manager := newServeResponseRunManager()
	t.Cleanup(manager.Close)
	run := newResponseRun("resp-anchor-index", "sess-anchor-index", "", "mock", time.Now().Unix(), nil)
	run.clientMessageID = "client-anchor-index"
	run.anchorRowID = 77
	run.anchorAvailable = true
	created, duplicate, err := manager.createOrGetByIdempotency(run, "")
	if err != nil || duplicate || created != run {
		t.Fatalf("create run: created=%p duplicate=%v err=%v", created, duplicate, err)
	}
	manager.setActiveRun(run.sessionID, run.id)
	srv := &serveServer{responseRuns: manager}
	response := srv.transcriptResponseFromSnapshot(run.sessionID, session.TranscriptSnapshot{})
	if response.ActiveResponseID != run.id || response.RunEpoch <= 0 || response.ClientMessageID != "client-anchor-index" || response.AnchorRowID != 77 {
		t.Fatalf("active transcript anchor = %+v", response)
	}
}

func TestHandleSessionTranscriptReturnsCompleteCompactIdentityIndex(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	messages := []*session.Message{
		session.NewMessage(sess.ID, core.SystemText("secret"), -1),
		session.NewMessage(sess.ID, core.UserText("hello"), -1),
		session.NewMessage(sess.ID, core.AssistantText("answer"), -1),
		session.NewMessage(sess.ID, core.Message{Role: core.RoleEvent}, -1),
	}
	for _, msg := range messages {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil)
	rr := webtest.Serve(srv.handleSessionByID, req)
	webtest.Status(t, rr, http.StatusOK)
	var body struct {
		Rev  int64 `json:"rev"`
		Rows struct {
			Seqs  []int   `json:"seqs"`
			IDs   []int64 `json:"ids"`
			Roles string  `json:"roles"`
			Flags []uint8 `json:"flags"`
		} `json:"rows"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body), "decode")
	if body.Rev != 4 || body.Rows.Roles != "uae" {
		t.Fatalf("body=%+v", body)
	}
	if len(body.Rows.IDs) != 3 || body.Rows.IDs[0] != messages[1].ID || body.Rows.IDs[2] != messages[3].ID {
		t.Fatalf("ids=%v", body.Rows.IDs)
	}
	if len(body.Rows.Seqs) != len(body.Rows.IDs) || len(body.Rows.Flags) != len(body.Rows.IDs) {
		t.Fatalf("parallel arrays differ: seqs=%d ids=%d flags=%d", len(body.Rows.Seqs), len(body.Rows.IDs), len(body.Rows.Flags))
	}
	var wireBody struct {
		Rows struct {
			Flags json.RawMessage `json:"flags"`
		} `json:"rows"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &wireBody), "decode wire shape")
	if len(wireBody.Rows.Flags) == 0 || wireBody.Rows.Flags[0] != '[' {
		t.Fatalf("flags must be a JSON number array for browser clients, got %s", wireBody.Rows.Flags)
	}
	if got := rr.Header().Get("X-Transcript-Rev"); got != "4" {
		t.Fatalf("X-Transcript-Rev=%q", got)
	}
	etag := rr.Header().Get("ETag")
	if etag == "" {
		t.Fatal("missing ETag")
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil)
	req.Header.Set("If-None-Match", etag)
	rr = webtest.Serve(srv.handleSessionByID, req)
	webtest.Status(t, rr, http.StatusNotModified, "conditional")
}

func TestHandleSessionTranscriptDoesNotTruncateIdentityIndex(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	for i := 0; i < sessionMessagesPageSize+17; i++ {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText(fmt.Sprintf("row-%d", i)), -1)); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil))
	var body struct {
		Rows struct {
			IDs []int64 `json:"ids"`
		} `json:"rows"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body))
	if got, want := len(body.Rows.IDs), sessionMessagesPageSize+17; got != want {
		t.Fatalf("identity index truncated: got=%d want=%d", got, want)
	}
}

func TestHandleSessionTranscriptBodiesExpandsWholeTurnAndMarksToolError(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	callID := "call-broken"
	messages := []*session.Message{
		session.NewMessage(sess.ID, core.UserText("do it"), -1),
		session.NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{ID: callID, Name: "shell"}}}}, -1),
		session.NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{ID: callID, Name: "shell", IsError: true}}}}, -1),
		session.NewMessage(sess.ID, core.AssistantText("failed"), -1),
		session.NewMessage(sess.ID, core.UserText("next turn"), -1),
	}
	for _, msg := range messages {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, msg), "AddMessage")
	}

	url := "/v1/sessions/" + sess.ID + "/transcript/bodies?ids=" + strconv.FormatInt(messages[1].ID, 10)
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, url, nil))
	webtest.Status(t, rr, http.StatusOK)
	var body struct {
		Rev      int64                 `json:"rev"`
		Messages []sessionMessageEntry `json:"messages"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body))
	if len(body.Messages) != 4 {
		t.Fatalf("whole turn not returned: got=%d body=%s", len(body.Messages), rr.Body.String())
	}
	if len(body.Messages[1].Parts) != 1 || !body.Messages[1].Parts[0].ToolError {
		t.Fatalf("tool call lacks whole-turn error context: %+v", body.Messages[1])
	}
	if body.Messages[3].ID != messages[3].ID {
		t.Fatalf("turn expansion crossed boundary or omitted tail: %+v", body.Messages)
	}
	if got := rr.Header().Get("X-Transcript-Rev"); got != strconv.FormatInt(body.Rev, 10) {
		t.Fatalf("revision header=%q body rev=%d", got, body.Rev)
	}
}

func TestHandleSessionTranscriptBodiesLoadsLargeTurnAtomicallyWithFarEndToolContext(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	const toolRows = 700
	const toolCalls = toolRows / 2
	messages := make([]*session.Message, 0, toolRows+2)
	messages = append(messages, session.NewMessage(sess.ID, core.UserText("large tool turn"), -1))
	for i := 0; i < toolCalls; i++ {
		callID := fmt.Sprintf("call-%03d", i)
		name := "read_file"
		if i == toolCalls-1 {
			name = "update_plan"
		}
		messages = append(messages, session.NewMessage(sess.ID, core.Message{
			Role: core.RoleAssistant,
			Parts: []core.Part{{Type: core.PartToolCall, ToolCall: &core.ToolCall{
				ID: callID, Name: name,
			}}},
		}, -1))
		messages = append(messages, session.NewMessage(sess.ID, core.Message{
			Role: core.RoleTool,
			Parts: []core.Part{{Type: core.PartToolResult, ToolResult: &core.ToolResult{
				ID: callID, Name: name, IsError: i == toolCalls-1,
			}}},
		}, -1))
	}
	messages = append(messages, session.NewMessage(sess.ID, core.UserText("next turn"), -1))
	for i, msg := range messages {
		if err := store.AddMessage(ctx, sess.ID, msg); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	url := "/v1/sessions/" + sess.ID + "/transcript/bodies?ids=" + strconv.FormatInt(messages[0].ID, 10)
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, url, nil))
	webtest.Status(t, rr, http.StatusOK)
	var body struct {
		Rev      int64                 `json:"rev"`
		Messages []sessionMessageEntry `json:"messages"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &body))
	if got, want := len(body.Messages), toolRows+1; got != want {
		t.Fatalf("large turn rows=%d want=%d", got, want)
	}
	if body.Messages[0].ID != messages[0].ID || body.Messages[len(body.Messages)-1].ID != messages[len(messages)-2].ID {
		t.Fatalf("response did not preserve the complete user-bounded turn: first=%d last=%d", body.Messages[0].ID, body.Messages[len(body.Messages)-1].ID)
	}
	farCall := body.Messages[len(body.Messages)-2]
	farResult := body.Messages[len(body.Messages)-1]
	if len(farCall.Parts) != 1 || farCall.Parts[0].ToolName != "update_plan" || !farCall.Parts[0].ToolError {
		t.Fatalf("far-end tool call lost result/error context: %+v", farCall)
	}
	if len(farResult.Parts) != 1 || farResult.Parts[0].ToolName != "update_plan" || !farResult.Parts[0].ToolError {
		t.Fatalf("far-end update_plan result lost conversion semantics: %+v", farResult)
	}
}

func TestHandleSessionsSelectedTranscriptSideloadMatchesTranscriptEndpointsAndIsBounded(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	const totalTurns = 20
	for i := 0; i < totalTurns; i++ {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText(fmt.Sprintf("turn-%02d", i)), -1)); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/sessions?selected_session="+sess.ID+"&selected_only=1&include_transcript=1", nil)
	rr := webtest.Serve(srv.handleSessions, req)
	webtest.Status(t, rr, http.StatusOK, "sessions")
	var startup struct {
		SelectedSession    *webSelectedSessionEntry   `json:"selected_session"`
		SelectedTranscript *transcriptStartupSideload `json:"selected_transcript"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &startup), "decode sessions")
	if startup.SelectedSession == nil || startup.SelectedSession.ID != sess.ID {
		t.Fatalf("selected session=%+v", startup.SelectedSession)
	}
	if startup.SelectedTranscript == nil {
		t.Fatalf("missing selected transcript sideload: %s", rr.Body.String())
	}
	if got, want := len(startup.SelectedTranscript.Index.Rows.IDs), totalTurns; got != want {
		t.Fatalf("sideload index rows=%d want=%d", got, want)
	}
	if got, want := len(startup.SelectedTranscript.Bodies.Messages), transcriptStartupViewportTurns; got != want {
		t.Fatalf("sideload bodies=%d want bounded %d", got, want)
	}
	if startup.SelectedTranscript.Index.Rev != startup.SelectedTranscript.Bodies.Rev {
		t.Fatalf("sideload revisions differ: index=%d bodies=%d", startup.SelectedTranscript.Index.Rev, startup.SelectedTranscript.Bodies.Rev)
	}

	indexRec := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript", nil))
	webtest.Status(t, indexRec, http.StatusOK, "index")
	var endpointIndex transcriptResponse
	must.NoErr(t, json.Unmarshal(indexRec.Body.Bytes(), &endpointIndex))
	if got, want := startup.SelectedTranscript.IndexETag, indexRec.Header().Get("ETag"); got != want || got == "" {
		t.Fatalf("sideload index etag=%q endpoint=%q", got, want)
	}
	gotIndex, _ := json.Marshal(startup.SelectedTranscript.Index)
	wantIndex, _ := json.Marshal(endpointIndex)
	if string(gotIndex) != string(wantIndex) {
		t.Fatalf("sideload index diverges from endpoint:\n got %s\nwant %s", gotIndex, wantIndex)
	}

	anchors := make([]string, 0, transcriptStartupViewportTurns)
	for _, message := range startup.SelectedTranscript.Bodies.Messages {
		anchors = append(anchors, strconv.FormatInt(message.ID, 10))
	}
	bodiesReq := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strings.Join(anchors, ","), nil)
	bodiesRec := webtest.Serve(srv.handleSessionByID, bodiesReq)
	webtest.Status(t, bodiesRec, http.StatusOK, "bodies")
	var endpointBodies transcriptBodiesResponse
	must.NoErr(t, json.Unmarshal(bodiesRec.Body.Bytes(), &endpointBodies))
	gotBodies, _ := json.Marshal(startup.SelectedTranscript.Bodies)
	wantBodies, _ := json.Marshal(endpointBodies)
	if string(gotBodies) != string(wantBodies) {
		t.Fatalf("sideload bodies diverge from endpoint:\n got %s\nwant %s", gotBodies, wantBodies)
	}
}

func TestHandleSessionsMessageCountMatchesConversationAcrossSelectedTranscriptResponses(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "mock", Model: "mock-model", InputLimit: 4000}})
	defer llm.RegisterConfigLimits(nil)
	if usage := persistedContextUsage(&session.Session{Provider: "mock", Model: "mock-model"}, ""); usage != nil {
		t.Fatalf("context usage without a persisted baseline = %+v, want nil", usage)
	}
	if usage := persistedContextUsage(&session.Session{Provider: "mock", Model: "mock-model", LastTotalTokens: 10}, ""); usage == nil || usage.InputLimit != 4000 {
		t.Fatalf("provider fallback context usage = %+v, want input limit 4000", usage)
	}

	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	messages := []*session.Message{
		session.NewMessage(sess.ID, core.SystemText("internal system prompt"), -1),
		session.NewMessage(sess.ID, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{{Type: core.PartText, Text: "internal developer prompt"}}}, -1),
		session.NewMessage(sess.ID, core.UserText("run the tools"), -1),
	}
	for i := 0; i < 12; i++ {
		callID := fmt.Sprintf("call-count-%02d", i)
		messages = append(messages,
			session.NewMessage(sess.ID, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
				Type: core.PartToolCall,
				ToolCall: &core.ToolCall{
					ID: callID, Name: "read_file",
				},
			}}}, -1),
			session.NewMessage(sess.ID, core.Message{Role: core.RoleTool, Parts: []core.Part{{
				Type: core.PartToolResult,
				ToolResult: &core.ToolResult{
					ID: callID, Name: "read_file", Content: "internal result",
				},
			}}}, -1),
			session.NewMessage(sess.ID, core.Message{Role: core.RoleEvent}, -1),
		)
	}
	messages = append(messages,
		session.NewMessage(sess.ID, core.AssistantText("tools complete"), -1),
		session.NewMessage(sess.ID, core.UserText("[Context Compaction] internal summary"), -1),
	)
	compactionTail := session.NewMessage(sess.ID, core.AssistantText("retained internal tail"), -1)
	compactionTail.CompactionTail = true
	messages = append(messages, compactionTail,
		session.NewMessage(sess.ID, core.UserText("what happened?"), -1),
		session.NewMessage(sess.ID, core.AssistantText("all done"), -1),
	)
	for i, message := range messages {
		if err := store.AddMessage(ctx, sess.ID, message); err != nil {
			t.Fatalf("AddMessage %d: %v", i, err)
		}
	}

	indexer, ok := store.(session.TranscriptIndexer)
	if !ok {
		t.Fatal("test store does not implement TranscriptIndexer")
	}
	snapshot, err := indexer.GetTranscriptSnapshot(ctx, sess.ID)
	must.NoErr(t, err, "GetTranscriptSnapshot")
	const conversationCount = 4
	transcriptRowCount := len(snapshot.Items)
	if transcriptRowCount <= conversationCount {
		t.Fatalf("transcript rows=%d, want more than conversation count %d", transcriptRowCount, conversationCount)
	}
	// Reproduce the live corruption: the legacy context checkpoint tracks raw
	// model/transcript rows and must never be exposed as the conversation count.
	must.NoErr(t, store.UpdateContextEstimate(ctx, sess.ID, 1234, transcriptRowCount, 0), "UpdateContextEstimate")

	type sessionsResponse struct {
		Sessions           []webSessionEntry          `json:"sessions"`
		SelectedSession    *webSelectedSessionEntry   `json:"selected_session"`
		SelectedTranscript *transcriptStartupSideload `json:"selected_transcript"`
	}
	requestSessions := func(path string) sessionsResponse {
		t.Helper()
		rr := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != http.StatusOK {
			t.Fatalf("GET %s: status=%d body=%s", path, rr.Code, rr.Body.String())
		}
		var response sessionsResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &response); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return response
	}

	normal := requestSessions("/v1/sessions?selected_session=" + sess.ID)
	if len(normal.Sessions) != 1 || normal.Sessions[0].MsgCount != conversationCount {
		t.Fatalf("normal sessions count=%+v, want %d", normal.Sessions, conversationCount)
	}
	if normal.Sessions[0].Model != sess.Model {
		t.Fatalf("normal session model=%q, want %q", normal.Sessions[0].Model, sess.Model)
	}
	if normal.SelectedSession == nil || normal.SelectedSession.MsgCount != conversationCount {
		t.Fatalf("normal selected_session=%+v, want count %d", normal.SelectedSession, conversationCount)
	}
	if normal.SelectedSession.Model != sess.Model {
		t.Fatalf("selected session model=%q, want %q", normal.SelectedSession.Model, sess.Model)
	}
	if usage := normal.SelectedSession.ContextUsage; usage == nil || usage.UsedTokens != 1234 || usage.InputLimit != 4000 || !usage.Estimated {
		t.Fatalf("selected session context usage=%+v, want used=1234 limit=4000 estimated", usage)
	}

	selectedByID := requestSessions("/v1/sessions?selected_session=" + sess.ID + "&selected_only=1&include_transcript=1")
	if len(selectedByID.Sessions) != 0 || selectedByID.SelectedSession == nil || selectedByID.SelectedSession.MsgCount != conversationCount {
		t.Fatalf("selected_only by ID=%+v, want count %d and no sessions", selectedByID, conversationCount)
	}
	if selectedByID.SelectedTranscript == nil {
		t.Fatal("selected_only by ID omitted transcript sideload")
	}
	if got := len(selectedByID.SelectedTranscript.Index.Rows.IDs); got != transcriptRowCount {
		t.Fatalf("selected transcript rows=%d, want independent raw row count %d", got, transcriptRowCount)
	}

	selectedByNumber := requestSessions("/v1/sessions?selected_session=" + strconv.FormatInt(sess.Number, 10) + "&selected_only=1")
	if len(selectedByNumber.Sessions) != 0 || selectedByNumber.SelectedSession == nil || selectedByNumber.SelectedSession.MsgCount != conversationCount {
		t.Fatalf("selected_only by number=%+v, want count %d and no sessions", selectedByNumber, conversationCount)
	}

	statusRec := webtest.Serve(srv.handleSessionsStatus, httptest.NewRequest(http.MethodGet, "/v1/sessions/status", nil))
	webtest.Status(t, statusRec, http.StatusOK, "status endpoint")
	var status struct {
		Sessions []sessionsStatusTestEntry `json:"sessions"`
	}
	must.NoErr(t, json.Unmarshal(statusRec.Body.Bytes(), &status), "decode status")
	if len(status.Sessions) != 1 || status.Sessions[0].ID != sess.ID || status.Sessions[0].MsgCount != conversationCount {
		t.Fatalf("status sessions=%+v, want count %d", status.Sessions, conversationCount)
	}
}

type countingTranscriptSideloadStore struct {
	session.Store
	indexer       session.TranscriptIndexer
	snapshotCalls int
	bodyCalls     int
}

func (s *countingTranscriptSideloadStore) GetTranscriptIndex(ctx context.Context, sessionID string) (int64, []session.TranscriptIndexItem, error) {
	return s.indexer.GetTranscriptIndex(ctx, sessionID)
}

func (s *countingTranscriptSideloadStore) GetTranscriptSnapshot(ctx context.Context, sessionID string) (session.TranscriptSnapshot, error) {
	s.snapshotCalls++
	return s.indexer.GetTranscriptSnapshot(ctx, sessionID)
}

func (s *countingTranscriptSideloadStore) GetMessagesByTranscriptRanges(ctx context.Context, sessionID string, ranges []session.TranscriptRange) (int64, []session.Message, error) {
	s.bodyCalls++
	return s.indexer.GetMessagesByTranscriptRanges(ctx, sessionID, ranges)
}

func (s *countingTranscriptSideloadStore) TranscriptRev(ctx context.Context, sessionID string) (int64, error) {
	return s.indexer.TranscriptRev(ctx, sessionID)
}

func TestHandleSessionsTranscriptSideloadIsExplicitAndSelectedOnly(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	indexer, ok := store.(session.TranscriptIndexer)
	if !ok {
		t.Fatal("test store does not implement TranscriptIndexer")
	}
	counting := &countingTranscriptSideloadStore{Store: store, indexer: indexer}
	srv.store = counting

	plainRec := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, "/v1/sessions", nil))
	webtest.Status(t, plainRec, http.StatusOK, "plain")
	if strings.Contains(plainRec.Body.String(), "selected_transcript") || counting.snapshotCalls != 0 || counting.bodyCalls != 0 {
		t.Fatalf("ordinary sidebar listing enriched transcripts: snapshots=%d bodies=%d body=%s", counting.snapshotCalls, counting.bodyCalls, plainRec.Body.String())
	}

	selectedRec := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, "/v1/sessions?selected_session="+sess.ID, nil))
	webtest.Status(t, selectedRec, http.StatusOK, "selected")
	if strings.Contains(selectedRec.Body.String(), "selected_transcript") || counting.snapshotCalls != 0 || counting.bodyCalls != 0 {
		t.Fatalf("selection without include flag loaded transcript: snapshots=%d bodies=%d body=%s", counting.snapshotCalls, counting.bodyCalls, selectedRec.Body.String())
	}

	invalidRec := webtest.Serve(srv.handleSessions, httptest.NewRequest(http.MethodGet, "/v1/sessions?include_transcript=1", nil))
	webtest.Status(t, invalidRec, http.StatusBadRequest, "include without selected")
}

func TestHandleSessionTranscriptBodiesCapsTurnAnchorsAndMalformedQuerySize(t *testing.T) {
	srv, store, sess := newTranscriptHandlerServer(t)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText(fmt.Sprintf("turn-%d", i)), -1)))
	}

	anchors := make([]string, transcriptBodiesMaxAnchors+1)
	for i := range anchors {
		anchors[i] = strconv.Itoa(i + 1)
	}
	req := httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+strings.Join(anchors, ","), nil)
	rr := webtest.Serve(srv.handleSessionByID, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), strconv.Itoa(transcriptBodiesMaxAnchors)) {
		t.Fatalf("anchor cap status=%d body=%s", rr.Code, rr.Body.String())
	}

	oversized := strings.Repeat("1,", transcriptBodiesMaxQueryBytes) + "1"
	req = httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sess.ID+"/transcript/bodies?ids="+oversized, nil)
	rr = webtest.Serve(srv.handleSessionByID, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "too long") {
		t.Fatalf("query size status=%d body=%s", rr.Code, rr.Body.String())
	}
}
