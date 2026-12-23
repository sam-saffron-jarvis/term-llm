package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

type serveCompactionContextTool struct{}

func (*serveCompactionContextTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "test_context", Schema: map[string]any{"type": "object"}}
}
func (*serveCompactionContextTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}
func (*serveCompactionContextTool) Preview(json.RawMessage) string { return "" }
func (*serveCompactionContextTool) PrepareRequestContext(_ context.Context, req *core.Request) error {
	req.TurnContext.Plan = "request-only plan"
	return nil
}

func newServeCompactionTestRuntime(t *testing.T, provider core.Provider) (*serveRuntime, []core.Message) {
	t.Helper()
	ctx := context.Background()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	sess := &session.Session{
		ID: "compact-session", Provider: "mock", ProviderKey: "mock", Model: "mock-model",
		Mode: session.ModeChat, Origin: session.OriginWeb, Status: session.StatusActive,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	history := []core.Message{
		core.UserText("first question"), core.AssistantText("first answer"),
		core.UserText("second question"), core.AssistantText("second answer"),
	}
	stored := make([]session.Message, 0, len(history))
	for i, message := range history {
		stored = append(stored, *session.NewMessage(sess.ID, message, i/2))
	}
	if err := store.ReplaceMessages(ctx, sess.ID, stored); err != nil {
		t.Fatal(err)
	}
	engine := engine.NewEngine(provider, nil)
	engine.RegisterTool(&serveCompactionContextTool{})
	return &serveRuntime{
		provider: provider, providerKey: "mock", defaultModel: "mock-model",
		engine: engine, store: store, sessionMeta: sess,
		history: history, historyPersisted: true,
	}, history
}

func TestServeRuntimeCompactSessionPersistsAndReplacesActiveHistory(t *testing.T) {
	ctx := context.Background()
	provider := mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{
		Text:  "Continue from the second answer.",
		Usage: core.Usage{InputTokens: 20, OutputTokens: 5},
	})
	rt, history := newServeCompactionTestRuntime(t, provider)
	store, sess := rt.store, rt.sessionMeta

	result, err := rt.compactSession(ctx, sess.ID)
	if err != nil {
		t.Fatalf("compactSession: %v", err)
	}
	if result == nil || result.OriginalCount != len(history) {
		t.Fatalf("result = %+v, want original count %d", result, len(history))
	}
	for _, message := range rt.history {
		if message.Role == core.RoleDeveloper || strings.Contains(core.MessageText(message), "request-only plan") {
			t.Fatalf("request-only compaction context leaked into runtime history: %#v", rt.history)
		}
	}
	if len(rt.history) == 0 || !rt.historyPersisted {
		t.Fatalf("runtime history was not replaced: persisted=%v history=%+v", rt.historyPersisted, rt.history)
	}
	active, err := session.LoadActiveMessages(ctx, store, rt.sessionMeta)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != len(rt.history) {
		t.Fatalf("persisted active messages = %d, runtime history = %d", len(active), len(rt.history))
	}
	if rt.sessionMeta.CompactionCount != 1 {
		t.Fatalf("compaction count = %d, want 1", rt.sessionMeta.CompactionCount)
	}
	if result.CacheRoutingID == "" || rt.sessionMeta.CacheRoutingID != result.CacheRoutingID {
		t.Fatalf("manual compaction routing ID = %q, runtime routing ID = %q", result.CacheRoutingID, rt.sessionMeta.CacheRoutingID)
	}
	if rt.cumulativeUsage.InputTokens != 20 || rt.cumulativeUsage.OutputTokens != 5 {
		t.Fatalf("cumulative usage = %+v", rt.cumulativeUsage)
	}
}

// Manual compaction after a turn is asked as one more turn on that turn's
// request, so the provider can serve the summary's history from its cache.
func TestServeRuntimeManualCompactionReusesLastTurn(t *testing.T) {
	ctx := context.Background()
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("third answer").AddTextResponse("Manual brief.")
	rt, _ := newServeCompactionTestRuntime(t, provider)
	input := core.UserText("third question")
	input.ClientMessageID = "client-third"
	tools := []core.ToolSpec{(&serveCompactionContextTool{}).Spec()}
	if _, err := rt.Run(ctx, true, false, []core.Message{input}, core.Request{SessionID: rt.sessionMeta.ID, Tools: tools}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := rt.compactSession(ctx, rt.sessionMeta.ID); err != nil {
		t.Fatalf("compactSession: %v", err)
	}
	requests := provider.RecordedRequests()
	if len(requests) != 2 {
		t.Fatalf("provider requests = %d, want the turn and its summary", len(requests))
	}
	turn, summary := requests[0], requests[1]
	if summary.Ephemeral || summary.SessionID != turn.SessionID || summary.CacheRoutingID != turn.CacheRoutingID || summary.Model != turn.Model {
		t.Fatalf("summary identity = %q/%q/%q (ephemeral=%v), want the turn's %q/%q/%q", summary.SessionID, summary.CacheRoutingID, summary.Model, summary.Ephemeral, turn.SessionID, turn.CacheRoutingID, turn.Model)
	}
	if !reflect.DeepEqual(summary.Tools, turn.Tools) || summary.ToolChoice != turn.ToolChoice {
		t.Fatalf("summary tools/choice = %v/%v, want the turn's %v/%v", summary.Tools, summary.ToolChoice, turn.Tools, turn.ToolChoice)
	}
	n := len(turn.Messages)
	if len(summary.Messages) != n+2 || !reflect.DeepEqual(summary.Messages[:n], turn.Messages) {
		t.Fatalf("summary history (%d messages) does not extend the turn's exact history (%d messages)", len(summary.Messages), n)
	}
	if got := core.MessageText(summary.Messages[n]); got != "third answer" {
		t.Fatalf("summary message %d = %q, want the turn's reply", n, got)
	}
	if got := core.MessageText(summary.Messages[n+1]); got != engine.CompactionPrompt {
		t.Fatalf("summary ends with %.60q, want the compaction prompt", got)
	}
}

type nativeCompactProvider struct {
	*mockprovider.MockProvider
	calls    int
	imported string
	err      error
}

func (p *nativeCompactProvider) ImportProviderState(state []byte) error {
	p.imported = string(state)
	return nil
}

func (p *nativeCompactProvider) ResetConversation() {
	p.imported = ""
}

func (p *nativeCompactProvider) NativeCompact(context.Context, core.NativeCompactRequest) (*core.NativeCompactResult, error) {
	p.calls++
	if p.err != nil {
		return nil, p.err
	}
	return &core.NativeCompactResult{PreTokens: 900, PostTokens: 300}, nil
}

func TestServeRuntimeCompactSessionPrefersNativeCompaction(t *testing.T) {
	ctx := context.Background()
	provider := &nativeCompactProvider{MockProvider: mockprovider.NewMockProvider("mock")}
	rt, history := newServeCompactionTestRuntime(t, provider)
	sessionID := rt.sessionMeta.ID
	stateStore := rt.store.(session.ProviderStateStore)
	const checkpoint = `{"session_id":"provider-session"}`
	if err := stateStore.SaveProviderState(ctx, sessionID, "mock", []byte(checkpoint)); err != nil {
		t.Fatal(err)
	}
	rt.beginCompactionActivity()
	prepared, err := rt.prepareCompaction(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := prepared.execute(ctx)
	rt.finishCompactionActivityWithRelease(err, prepared.release)
	if err != nil || result != nil || provider.calls != 1 {
		t.Fatalf("execute = %+v, %v; native calls = %d", result, err, provider.calls)
	}
	if len(rt.history) != len(history) || rt.sessionMeta.CompactionCount != 0 {
		t.Fatalf("native compaction rewrote the transcript: history=%d count=%d", len(rt.history), rt.sessionMeta.CompactionCount)
	}
	if state, err := stateStore.LoadProviderState(ctx, sessionID, "mock"); err != nil || string(state) != checkpoint || provider.imported != checkpoint {
		t.Fatalf("native continuation: live=%q, durable=%q, error=%v", provider.imported, state, err)
	}
	if got := rt.activitySnapshot(); got.Status != "completed" || got.Message != "Context compacted natively (900 → 300 tokens)." {
		t.Fatalf("activity = %+v", got)
	}
}

// Native compaction runs against the provider's own session, which may be the
// thing that is broken: Claude Code cannot compact a single oversized exchange.
// The transcript compaction does not depend on that session and must still run.
func TestServeRuntimeCompactSessionFallsBackWhenNativeCompactionFails(t *testing.T) {
	ctx := context.Background()
	provider := &nativeCompactProvider{
		MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("Continue from the second answer.").AddTextResponse("Fresh answer."),
		err:          errors.New("claude-bin native compact: Prompt is too long; a single-exchange conversation cannot be compacted"),
	}
	rt, history := newServeCompactionTestRuntime(t, provider)
	sessionID := rt.sessionMeta.ID
	stateStore := rt.store.(session.ProviderStateStore)
	const checkpoint = `{"session_id":"provider-session"}`
	if err := stateStore.SaveProviderState(ctx, sessionID, "mock", []byte(checkpoint)); err != nil {
		t.Fatal(err)
	}
	if err := stateStore.SaveProviderState(ctx, sessionID, "other-provider", []byte(checkpoint)); err != nil {
		t.Fatal(err)
	}
	rt.beginCompactionActivity()
	prepared, err := rt.prepareCompaction(ctx, sessionID)
	if err != nil {
		t.Fatal(err)
	}
	result, err := prepared.execute(ctx)
	rt.finishCompactionActivityWithRelease(err, prepared.release)
	if err != nil || provider.calls != 1 {
		t.Fatalf("execute err = %v; native calls = %d", err, provider.calls)
	}
	if result == nil || result.OriginalCount != len(history) {
		t.Fatalf("transcript compaction did not run: %+v", result)
	}
	if rt.sessionMeta.CompactionCount != 1 {
		t.Fatalf("compaction count = %d, want 1", rt.sessionMeta.CompactionCount)
	}
	if state, err := stateStore.LoadProviderState(ctx, sessionID, "mock"); err != nil || len(state) != 0 || provider.imported != "" {
		t.Fatalf("stale continuation: live=%q, durable=%q, error=%v", provider.imported, state, err)
	}
	if state, err := stateStore.LoadProviderState(ctx, sessionID, "other-provider"); err != nil || len(state) != 0 {
		t.Fatalf("another provider's stale checkpoint: state=%q, error=%v", state, err)
	}
	if _, err := rt.Run(ctx, true, false, []core.Message{core.UserText("next question")}, core.Request{SessionID: sessionID}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if provider.imported != "" {
		t.Fatalf("next run restored stale continuation %q", provider.imported)
	}
}

func TestServeRuntimeCompactSessionReturnsNativeCancellation(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		cancelParent bool
	}{
		{"parent cancelled", context.Canceled, true},
		// A provider's own child context can expire while the caller's is live.
		{"provider deadline", fmt.Errorf("claude-bin native compact: %w", context.DeadlineExceeded), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &nativeCompactProvider{MockProvider: mockprovider.NewMockProvider("mock"), err: tc.err}
			rt, history := newServeCompactionTestRuntime(t, provider)
			prepared, err := rt.prepareCompaction(context.Background(), rt.sessionMeta.ID)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelParent {
				cancel()
			}
			result, err := prepared.execute(ctx)
			prepared.release()
			if !errors.Is(err, tc.err) && !errors.Is(err, context.Canceled) || result != nil {
				t.Fatalf("execute = %+v, %v; want %v", result, err, tc.err)
			}
			if len(rt.history) != len(history) || rt.sessionMeta.CompactionCount != 0 {
				t.Fatal("cancelled compaction fell back and rewrote the transcript")
			}
		})
	}
}

func TestServeRuntimeCompactSessionRestoresProviderStateBeforeAnyTurn(t *testing.T) {
	// A runtime rehydrated after a restart has run no turn yet, so the provider
	// has not imported its persisted resume state; native compaction needs it.
	ctx := context.Background()
	provider := &nativeCompactProvider{MockProvider: mockprovider.NewMockProvider("mock")}
	rt, _ := newServeCompactionTestRuntime(t, provider)
	if err := rt.store.(session.ProviderStateStore).SaveProviderState(ctx, rt.sessionMeta.ID, "mock", []byte(`{"session_id":"claude-1"}`)); err != nil {
		t.Fatal(err)
	}
	prepared, err := rt.prepareCompaction(ctx, rt.sessionMeta.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer prepared.release()
	if provider.imported != `{"session_id":"claude-1"}` {
		t.Fatalf("provider state not restored before compaction: %q", provider.imported)
	}
}

func TestServeRuntimeCompactSessionRejectsBusyRuntime(t *testing.T) {
	rt := &serveRuntime{}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if _, err := rt.compactSession(context.Background(), "session"); !errors.Is(err, errServeSessionBusy) {
		t.Fatalf("compactSession error = %v, want errServeSessionBusy", err)
	}
}

func TestServeSessionRuntimeCompactEndpoint(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	sess := &session.Session{
		ID: "web-compact", Provider: "mock", ProviderKey: "mock", Model: "mock-model",
		Mode: session.ModeChat, Origin: session.OriginWeb, Status: session.StatusActive,
		CreatedAt: time.Now(), UpdatedAt: time.Now(),
	}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	for _, message := range []core.Message{core.UserText("question"), core.AssistantText("answer")} {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, message, -1)); err != nil {
			t.Fatal(err)
		}
	}
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("Continue from the answer.")
	manager := newServeSessionManager(time.Minute, 4, func(context.Context) (*serveRuntime, error) {
		return &serveRuntime{
			provider: provider, providerKey: "mock", defaultModel: "mock-model",
			engine: engine.NewEngine(provider, nil), store: store,
		}, nil
	})
	t.Cleanup(manager.Close)
	server := &serveServer{sessionMgr: manager, store: store}

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/web-compact/runtime/compact", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	server.handleSessionByID(rr, req)
	if rr.Code != http.StatusAccepted {
		t.Fatalf("status/body = %d %q", rr.Code, rr.Body.String())
	}
	if !strings.Contains(rr.Body.String(), `"activity":`) {
		t.Fatalf("response = %q", rr.Body.String())
	}
	if activity := waitForServeCompaction(t, server, sess.ID); activity.Status != "completed" {
		t.Fatalf("compaction failed: %+v", activity)
	}
	stored, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.CompactionCount != 1 {
		t.Fatalf("compaction count = %d, want 1", stored.CompactionCount)
	}
}

// A compacted session's runtime history holds only the active tail. A later
// turn that falls back to snapshot persistence must replace only that tail:
// a plain replacement deleted every archived row and the compaction boundary.
// Unanswered user turns in the compacted tail carry no client_message_id (the
// archived originals keep theirs), so the next turn trims them as retries and
// always takes the snapshot path. That is how a stuck, compacted web session
// lost its whole history on the first post after the rescue.
func TestServeRunAfterCompactionPreservesArchivedTranscript(t *testing.T) {
	ctx := context.Background()
	provider := mockprovider.NewMockProvider("mock").
		AddTurn(mockprovider.MockTurn{Text: "Continue from the second answer."}).
		AddTextResponse("fresh answer")
	rt, _ := newServeCompactionTestRuntime(t, provider)
	store, sess := rt.store, rt.sessionMeta
	for _, text := range []string{"hi", "oh hello"} {
		unanswered := core.UserText(text)
		unanswered.ClientMessageID = "client-" + strings.ReplaceAll(text, " ", "-")
		rt.history = append(rt.history, unanswered)
	}
	seeded := make([]session.Message, 0, len(rt.history))
	for i, message := range rt.history {
		seeded = append(seeded, *session.NewMessage(sess.ID, message, i/2))
	}
	if err := store.ReplaceMessages(ctx, sess.ID, seeded); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.compactSession(ctx, sess.ID); err != nil {
		t.Fatalf("compactSession: %v", err)
	}
	compacted, err := store.Get(ctx, sess.ID)
	if err != nil || !session.HasCompactionBoundary(compacted) {
		t.Fatalf("no compaction boundary after compaction: %+v, %v", compacted, err)
	}
	before, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	// Rehydrate as a fresh runtime would after the idle TTL.
	rt.history, rt.historyPersisted, rt.sessionMeta = nil, false, compacted
	if !rt.restorePersistedHistory(ctx, compacted) {
		t.Fatal("restore failed")
	}
	input := core.UserText("next question")
	input.ClientMessageID = "client-next"
	if _, err := rt.Run(ctx, true, false, []core.Message{input}, core.Request{SessionID: sess.ID}); err != nil {
		t.Fatalf("Run: %v", err)
	}

	after, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.CompactionSeq != compacted.CompactionSeq || after.CompactionCount != compacted.CompactionCount {
		t.Fatalf("compaction boundary changed from %d/%d to %d/%d", compacted.CompactionSeq, compacted.CompactionCount, after.CompactionSeq, after.CompactionCount)
	}
	stored, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < compacted.CompactionSeq; i++ {
		if i >= len(stored) || stored[i].ID != before[i].ID || stored[i].TextContent != before[i].TextContent {
			t.Fatalf("archived row %d was rewritten or deleted: %d rows before, %d after", i, len(before), len(stored))
		}
	}
	var sawNext, sawAnswer bool
	for _, msg := range stored[compacted.CompactionSeq:] {
		sawNext = sawNext || msg.TextContent == "next question"
		sawAnswer = sawAnswer || strings.Contains(msg.TextContent, "fresh answer")
	}
	if !sawNext || !sawAnswer {
		t.Fatalf("new turn missing from active tail: %+v", stored[compacted.CompactionSeq:])
	}
}

// Only the saved messages of a web session still have its path notes and skill
// instructions in full. After a compaction the model must get them anyway, and
// in the same place for as long as the session lives.
func TestServeCompactionKeepsInstructions(t *testing.T) {
	llm.RegisterConfigLimits([]llm.ConfigModelLimit{{Provider: "mock", Model: "mock-model", InputLimit: 10_000}})
	defer llm.RegisterConfigLimits(nil)
	for _, automatic := range []bool{false, true} {
		t.Run(fmt.Sprintf("automatic=%v", automatic), func(t *testing.T) {
			ctx := context.Background()
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("The brief.").AddTextResponse("answer").AddTextResponse("answer")
			rt, _ := newServeCompactionTestRuntime(t, provider)
			id, filler := rt.sessionMeta.ID, strings.Repeat("filler ", 6000)
			note := session.NewPathNoteMessage(id, "- Useful finding.", core.PathNoteProvenance{SourceSessionID: "source", AnchorMessageID: 7}, -1)
			skill := session.NewMessage(id, core.Message{Role: core.RoleDeveloper, Parts: []core.Part{
				{Type: core.PartSkillActivation, SkillActivation: &core.SkillActivationProvenance{Name: "review"}}, {Type: core.PartText, Text: "Review instructions"},
			}}, -1)
			rows := []session.Message{*note, *skill}
			for _, message := range []core.Message{core.UserText("/review"), core.AssistantText(filler), core.UserText("question"), core.AssistantText("answer")} {
				rows = append(rows, *session.NewMessage(id, message, -1))
			}
			if err := rt.store.ReplaceMessages(ctx, id, rows); err != nil {
				t.Fatal(err)
			}
			restart := func() {
				t.Helper()
				sess, err := rt.store.Get(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				rt = &serveRuntime{provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, nil), store: rt.store, sessionMeta: sess, autoCompact: automatic}
				rt.engine.RegisterTool(&serveCompactionContextTool{})
				rt.engine.SetSessionRecords(session.EngineRecords(rt.store))
				if !rt.restorePersistedHistory(ctx, sess) {
					t.Fatal("restore failed")
				}
			}
			run := func(text string) []string {
				t.Helper()
				req := core.Request{SessionID: id, Tools: []core.ToolSpec{(&serveCompactionContextTool{}).Spec()}}
				if _, err := rt.Run(ctx, true, false, []core.Message{core.UserText(text)}, req); err != nil {
					t.Fatal(err)
				}
				requests := provider.RecordedRequests()
				return testutil.MessageTexts(requests[len(requests)-1].Messages)
			}

			restart()
			if !automatic {
				if _, err := rt.compactSession(ctx, id); err != nil {
					t.Fatal(err)
				}
			}
			sent := run("next question")
			if count := rt.sessionMeta.CompactionCount; count != 1 {
				t.Fatalf("compactions = %d", count)
			}
			at := slices.Index(sent, "developer: Review instructions")
			if at < 1 || !strings.Contains(core.MessageText(provider.RecordedRequests()[1].Messages[at-1]), "Useful finding.") {
				t.Fatalf("the model lost its instructions: %q", sent)
			}
			restart()
			if again := run("another question"); !slices.Equal(again[:len(sent)], sent) {
				t.Errorf("a restart changed what was sent:\n before %q\n after  %q", sent, again)
			}
		})
	}
}

// An explicit fresh-history run (Responses API without previous_response_id)
// owns the whole conversation: it resets the transcript, boundary included.
func TestServeReplaceHistoryRunResetsCompactedTranscript(t *testing.T) {
	ctx := context.Background()
	provider := mockprovider.NewMockProvider("mock").
		AddTurn(mockprovider.MockTurn{Text: "Continue from the second answer."}).
		AddTextResponse("fresh answer")
	rt, _ := newServeCompactionTestRuntime(t, provider)
	store, sess := rt.store, rt.sessionMeta
	if _, err := rt.compactSession(ctx, sess.ID); err != nil {
		t.Fatalf("compactSession: %v", err)
	}
	if compacted, err := store.Get(ctx, sess.ID); err != nil || !session.HasCompactionBoundary(compacted) {
		t.Fatalf("no compaction boundary: %+v, %v", compacted, err)
	}

	if _, err := rt.Run(ctx, true, true, []core.Message{core.UserText("brand new conversation")}, core.Request{SessionID: sess.ID}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	after, err := store.Get(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if session.HasCompactionBoundary(after) {
		t.Fatalf("boundary survived a whole-history replacement: %d/%d", after.CompactionSeq, after.CompactionCount)
	}
	stored, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range stored {
		if strings.Contains(msg.TextContent, "first question") || strings.Contains(msg.TextContent, "Continue from the second answer") {
			t.Fatalf("old transcript survived reset: %+v", stored)
		}
	}
	if len(stored) == 0 || !strings.Contains(stored[len(stored)-1].TextContent, "fresh answer") {
		t.Fatalf("new conversation not persisted: %+v", stored)
	}
}
