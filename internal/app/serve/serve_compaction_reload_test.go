package serve

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptnav"
	"github.com/term-llm/term-llm/internal/testutil"
)

type reloadInterruptProvider struct {
	*mockprovider.MockProvider
	onStream func(ctx context.Context, call int, req core.Request) (core.Stream, error)
	calls    atomic.Int32
}

func (p *reloadInterruptProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	return p.onStream(ctx, int(p.calls.Add(1)), req)
}

type blockingEventsStream struct {
	ctx    context.Context
	events []core.Event
	idx    int
	onEnd  func()
}

func (s *blockingEventsStream) Recv() (core.Event, error) {
	if s.idx < len(s.events) {
		ev := s.events[s.idx]
		s.idx++
		return ev, nil
	}
	if s.onEnd != nil {
		fn := s.onEnd
		s.onEnd = nil
		fn()
	}
	<-s.ctx.Done()
	return core.Event{}, s.ctx.Err()
}

func (s *blockingEventsStream) Close() error { return nil }

type reloadEchoTool struct {
	calls *atomic.Int32
}

func (reloadEchoTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "echo_tool", Schema: map[string]any{"type": "object"}}
}
func (reloadEchoTool) Preview(json.RawMessage) string { return "echo" }
func (t reloadEchoTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	if t.calls != nil {
		t.calls.Add(1)
	}
	return core.TextOutput("tool ok"), nil
}

// failToolAddStore injects transient failures on RoleTool AddMessage*,
// UpdateStreamingMessage*, and ReplaceMessages* calls.
type failToolAddStore struct {
	session.Store
	remaining        atomic.Int32
	failUpdateStream atomic.Int32
	failReplace      atomic.Bool
}

func (s *failToolAddStore) failIfTool(msg *session.Message) error {
	if msg != nil && msg.Role == core.RoleTool && s.remaining.Add(-1) >= 0 {
		return errors.New("transient tool result write error")
	}
	return nil
}

func (s *failToolAddStore) AddMessage(ctx context.Context, sessionID string, msg *session.Message) error {
	if err := s.failIfTool(msg); err != nil {
		return err
	}
	return s.Store.AddMessage(ctx, sessionID, msg)
}

func (s *failToolAddStore) AddMessageWithTranscriptRev(ctx context.Context, sessionID string, msg *session.Message) (int64, error) {
	if err := s.failIfTool(msg); err != nil {
		return 0, err
	}
	return s.Store.(session.TranscriptRevisionWriter).AddMessageWithTranscriptRev(ctx, sessionID, msg)
}

func (s *failToolAddStore) UpdateStreamingMessageWithTranscriptRev(ctx context.Context, sessionID string, msg *session.Message, finalizeText bool) (int64, error) {
	if s.failUpdateStream.Add(-1) >= 0 {
		return 0, errors.New("transient assistant update error")
	}
	return s.Store.(session.TranscriptRevisionWriter).UpdateStreamingMessageWithTranscriptRev(ctx, sessionID, msg, finalizeText)
}

func (s *failToolAddStore) ReplaceMessages(ctx context.Context, sessionID string, messages []session.Message) error {
	if s.failReplace.Load() {
		return errors.New("persistent replace error")
	}
	return s.Store.ReplaceMessages(ctx, sessionID, messages)
}

func (s *failToolAddStore) ReplaceMessagesWithTranscriptRev(ctx context.Context, sessionID string, messages []session.Message) (int64, error) {
	if s.failReplace.Load() {
		return 0, errors.New("persistent replace error")
	}
	return s.Store.(session.TranscriptRevisionWriter).ReplaceMessagesWithTranscriptRev(ctx, sessionID, messages)
}

func (s *failToolAddStore) ResetMessagesWithTranscriptRev(ctx context.Context, sessionID string, messages []session.Message) (int64, error) {
	return s.Store.(session.TranscriptRevisionWriter).ResetMessagesWithTranscriptRev(ctx, sessionID, messages)
}

func (s *failToolAddStore) GetTranscriptPrompts(ctx context.Context, sessionID string, q promptnav.Query) (promptnav.Page, error) {
	return s.Store.(session.TranscriptPromptReader).GetTranscriptPrompts(ctx, sessionID, q)
}

func seedCompactedReloadSession(t *testing.T, ctx context.Context, store session.Store, extraRetained ...core.Message) *session.Session {
	t.Helper()
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock-model", Mode: session.ModeChat, Origin: session.OriginWeb, CompactionSeq: -1}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	archive := []core.Message{core.UserText("earlier question"), core.AssistantText("earlier answer")}
	retained := append([]core.Message{core.UserText("keep this question"), core.AssistantText("retained answer")}, extraRetained...)
	var rows []session.Message
	for i, msg := range append(archive, retained...) {
		rows = append(rows, *session.NewMessage(sess.ID, msg, i))
	}
	if err := store.ReplaceMessages(ctx, sess.ID, rows); err != nil {
		t.Fatal(err)
	}
	compact := []core.Message{core.UserText(engine.SummaryPrefix + "summary"), core.AssistantText(engine.CompactionAckText)}
	_, _, sess, err := session.ApplyCompaction(ctx, store, sess, nil, &engine.CompactionResult{NewMessages: append(compact, retained...)})
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func newPrivateReloadTask(t *testing.T, parent context.Context) (*restart.Coordinator, context.Context, func()) {
	t.Helper()
	c := &restart.Coordinator{InterruptAfter: time.Millisecond}
	root, release, err := c.Root(parent)
	if err != nil {
		t.Fatal(err)
	}
	task, done := c.NewTask(root)
	stop, err := c.Bind(root, func(context.Context) error { return errors.New("no replacement in test") })
	if err != nil {
		done()
		release()
		t.Fatal(err)
	}
	return c, task, func() { stop(); done(); release() }
}

type compactedStateSnapshot struct {
	prompts               []string
	turns, tails, systems int
	boundary              int
	active                []session.Message
}

func readCompactedState(t *testing.T, ctx context.Context, store session.Store, sessID string) compactedStateSnapshot {
	t.Helper()
	page, err := store.(session.TranscriptPromptReader).GetTranscriptPrompts(ctx, sessID, promptnav.Query{})
	if err != nil {
		t.Fatal(err)
	}
	prompts := make([]string, len(page.Prompts))
	for i, p := range page.Prompts {
		prompts[i] = p.Snippet
	}
	meta, err := store.Get(ctx, sessID)
	if err != nil {
		t.Fatal(err)
	}
	active, err := session.LoadActiveMessages(ctx, store, meta)
	if err != nil {
		t.Fatal(err)
	}
	tails, systems := 0, 0
	for _, row := range active {
		if row.CompactionTail {
			tails++
		}
		if row.Role == core.RoleSystem {
			systems++
		}
	}
	return compactedStateSnapshot{prompts: prompts, turns: meta.UserTurns, tails: tails, systems: systems, boundary: meta.CompactionSeq, active: active}
}

func TestServeCompactedReloadPreservesTailAndPromptNavigation(t *testing.T) {
	for _, tc := range []struct {
		name, prompt string
		interrupt    bool
	}{
		{"normal-no-system", "", false},
		{"normal-with-system", "selected prompt", false},
		{"interrupt-no-system", "", true},
		{"interrupt-with-system", "selected prompt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := context.Background()
			store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
			sess := seedCompactedReloadSession(t, bg, store)
			before := readCompactedState(t, bg, store, sess.ID)

			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			var provider core.Provider = mockprovider.NewMockProvider("mock").AddTextResponse("next answer")
			if tc.interrupt {
				c, task, cleanup := newPrivateReloadTask(t, ctx)
				defer cleanup()
				provider = &reloadInterruptProvider{
					MockProvider: mockprovider.NewMockProvider("mock"),
					onStream: func(sctx context.Context, _ int, _ core.Request) (core.Stream, error) {
						c.Request()
						<-sctx.Done()
						return nil, sctx.Err()
					},
				}
				ctx = task
			}
			rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, nil), systemPrompt: tc.prompt}
			rt.inputs.Store(&SessionInputSelection{Prompt: tc.prompt})
			defer rt.Close()

			_, err := rt.Run(ctx, true, false, []core.Message{core.UserText("new question")}, core.Request{SessionID: sess.ID})
			var suspension *engine.SuspendedError
			if tc.interrupt {
				if !errors.As(err, &suspension) || !suspension.Continuation.DiscardPartial {
					t.Fatalf("expected DiscardPartial suspension, got %v", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}

			after := readCompactedState(t, bg, store, sess.ID)
			wantPrompts := append(slices.Clone(before.prompts), "new question")
			if after.boundary != before.boundary || !slices.Equal(after.prompts, wantPrompts) || after.turns != before.turns+1 || after.tails != before.tails || after.systems != 0 {
				t.Fatalf("after=%+v, want prompts=%q turns=%d tails=%d systems=0", after, wantPrompts, before.turns+1, before.tails)
			}
			if !tc.interrupt {
				return
			}
			hasContSystem := len(suspension.Continuation.Request.Messages) > 0 && suspension.Continuation.Request.Messages[0].Role == core.RoleSystem
			if hasContSystem != (tc.prompt != "") {
				t.Fatalf("continuation leading system = %t, want %t", hasContSystem, tc.prompt != "")
			}
			for _, msg := range rt.history {
				if msg.Role == core.RoleSystem {
					t.Fatalf("request-only system prompt leaked into rt.history: %+v", rt.history)
				}
			}
			resumedProvider := mockprovider.NewMockProvider("mock").AddTextResponse("resumed answer")
			rt.provider, rt.engine = resumedProvider, engine.NewEngine(resumedProvider, nil)
			resumeReq := suspension.Continuation.Request
			resumeReq.Resume = suspension.Continuation
			if _, err := rt.Run(bg, true, false, nil, resumeReq); err != nil {
				t.Fatalf("resume failed: %v", err)
			}
			resumed := readCompactedState(t, bg, store, sess.ID)
			if !slices.Equal(resumed.prompts, wantPrompts) || resumed.turns != before.turns+1 || resumed.tails != before.tails || resumed.systems != 0 || resumed.active[len(resumed.active)-1].TextContent != "resumed answer" {
				t.Fatalf("after resume: %+v", resumed)
			}
		})
	}
}

func TestServeReloadDiscardsPartialOnly(t *testing.T) {
	for _, tc := range []struct {
		name           string
		compacted      bool
		multiTurn      bool
		selectedPrompt string
	}{
		{"compacted-second-turn-keeps-committed", true, true, "selected prompt"},
		{"durable-system-selected-empty", false, false, ""},
		{"durable-system-selected-override", false, false, "override prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := context.Background()
			store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
			var sess *session.Session
			if tc.compacted {
				sess = seedCompactedReloadSession(t, bg, store)
			} else {
				sess = &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock-model", Mode: session.ModeChat, Origin: session.OriginWeb, CompactionSeq: -1}
				if err := store.Create(bg, sess); err != nil {
					t.Fatal(err)
				}
				if err := store.ReplaceMessages(bg, sess.ID, []session.Message{*session.NewMessage(sess.ID, core.SystemText("durable system prompt"), 0)}); err != nil {
					t.Fatal(err)
				}
			}
			before := readCompactedState(t, bg, store, sess.ID)

			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			c, task, cleanup := newPrivateReloadTask(t, ctx)
			defer cleanup()
			provider := &reloadInterruptProvider{
				MockProvider: mockprovider.NewMockProvider("mock"),
				onStream: func(sctx context.Context, call int, req core.Request) (core.Stream, error) {
					if tc.multiTurn && call == 1 {
						return mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{
							Text:      "running tool",
							ToolCalls: []core.ToolCall{{ID: "call-committed", Name: "echo_tool", Arguments: json.RawMessage(`{}`)}},
						}).Stream(sctx, req)
					}
					return &blockingEventsStream{
						ctx: sctx,
						events: []core.Event{
							{Type: core.EventTextDelta, Text: "provisional partial"},
							{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "call-partial", Name: "echo_tool", Arguments: json.RawMessage(`{}`)}},
						},
						onEnd: func() { c.Request() },
					}, nil
				},
			}
			eng := engine.NewEngine(provider, nil)
			if err := eng.RegisterTool(reloadEchoTool{}); err != nil {
				t.Fatal(err)
			}
			rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: eng, systemPrompt: tc.selectedPrompt}
			rt.inputs.Store(&SessionInputSelection{Prompt: tc.selectedPrompt})
			defer rt.Close()

			input := core.UserText("new question")
			input.AuthorID, input.ClientMessageID = "author-alice", "client-msg-1"
			_, err := rt.Run(task, true, false, []core.Message{input}, core.Request{SessionID: sess.ID, Tools: eng.Tools().AllSpecs()})
			var suspension *engine.SuspendedError
			if !errors.As(err, &suspension) || !suspension.Continuation.DiscardPartial {
				t.Fatalf("expected DiscardPartial suspension, got %v", err)
			}

			after := readCompactedState(t, bg, store, sess.ID)
			for i, prev := range before.active {
				if after.active[i].ID != prev.ID || after.active[i].CompactionTail != prev.CompactionTail || after.active[i].TextContent != prev.TextContent {
					t.Fatalf("active row %d mutated: got %+v, want %+v", i, after.active[i], prev)
				}
			}
			userRow := after.active[len(before.active)]
			if userRow.AuthorID != "author-alice" || userRow.ClientMessageID != "client-msg-1" {
				t.Fatalf("user metadata lost: %+v", userRow)
			}
			for _, row := range after.active {
				if strings.Contains(row.TextContent, "provisional partial") {
					t.Fatalf("partial assistant not discarded: %+v", row)
				}
			}
			wantLen := len(before.active) + 1
			if tc.multiTurn {
				wantLen += 2
			}
			if len(after.active) != wantLen || after.turns != before.turns+1 || after.tails != before.tails || after.systems != before.systems {
				t.Fatalf("unexpected active state: len=%d (want %d) turns=%d tails=%d systems=%d", len(after.active), wantLen, after.turns, after.tails, after.systems)
			}
		})
	}
}

func TestServeCompactedSnapshotFallbackAndDiscardEdgeCases(t *testing.T) {
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	sess := seedCompactedReloadSession(t, ctx, store, core.UserText("unanswered retry"))
	before := readCompactedState(t, ctx, store, sess.ID)

	provider := mockprovider.NewMockProvider("mock").AddTextResponse("fresh answer")
	rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, nil)}
	defer rt.Close()
	input := core.UserText("new question")
	input.ClientMessageID = "client-next"
	if _, err := rt.Run(ctx, true, false, []core.Message{input}, core.Request{SessionID: sess.ID}); err != nil {
		t.Fatal(err)
	}
	after := readCompactedState(t, ctx, store, sess.ID)
	wantPrompts := []string{"earlier question", "keep this question", "unanswered retry", "new question"}
	if after.tails != 3 || after.turns != before.turns+1 || !slices.Equal(after.prompts, wantPrompts) {
		t.Fatalf("snapshot fallback corrupted tail: tails=%d turns=%d prompts=%q", after.tails, after.turns, after.prompts)
	}

	// Reload failure during discardPartial must fail loudly and never leave rt.history stale.
	failRT := &serveRuntime{store: store, sessionMeta: nil, history: []core.Message{core.AssistantText("stale")}, historyPersisted: true}
	pFail := newServeRunPersistence(failRT, sess.ID, 0, serveRunSpec{stateful: true, persisted: true}, nil, []core.Message{core.UserText("q")}, false, "")
	pFail.initialPersisted = true
	if err := pFail.discardPartial(ctx); err == nil || failRT.history != nil || failRT.historyPersisted {
		t.Fatalf("reload failure must return error and clear history: err=%v history=%+v persisted=%t", err, failRT.history, failRT.historyPersisted)
	}

	// Unpersisted and fresh-history (pre-initial-commit) runs drop only the pending partial from rt.history.
	for _, spec := range []serveRunSpec{{stateful: true, persisted: false}, {stateful: true, persisted: true, replaceHistory: true}} {
		memRT := &serveRuntime{}
		p := newServeRunPersistence(memRT, sess.ID, 0, spec, nil, []core.Message{core.UserText("q")}, false, "")
		p.produced = []core.Message{core.AssistantText("partial")}
		p.pendingAssistantIdx = 0
		if err := p.discardPartial(ctx); err != nil {
			t.Fatalf("discardPartial(%+v) error = %v", spec, err)
		}
		if len(memRT.history) != 1 || memRT.history[0].Role != core.RoleUser || memRT.historyPersisted {
			t.Fatalf("unexpected fallback history for %+v: %+v persisted=%t", spec, memRT.history, memRT.historyPersisted)
		}
	}
}

func TestServeReloadRecoversTransientToolAppendFailure(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failCount      int32
		turn2Partial   bool
		wantFailClosed bool
	}{
		{"no-new-partial", 1, false, false},
		{"new-partial-after-heal", 1, true, false},
		{"new-partial-fails-then-heals", 2, true, false},
		{"persistent-failure-fails-closed", 5, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := context.Background()
			baseStore := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
			sess := seedCompactedReloadSession(t, bg, baseStore)
			before := readCompactedState(t, bg, baseStore, sess.ID)

			store := &failToolAddStore{Store: baseStore}
			store.remaining.Store(tc.failCount)

			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			c, task, cleanup := newPrivateReloadTask(t, ctx)
			defer cleanup()

			var toolCalls atomic.Int32
			provider := &reloadInterruptProvider{
				MockProvider: mockprovider.NewMockProvider("mock"),
				onStream: func(sctx context.Context, call int, req core.Request) (core.Stream, error) {
					if call == 1 {
						return mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{
							Text:      "running tool",
							ToolCalls: []core.ToolCall{{ID: "call-1", Name: "echo_tool", Arguments: json.RawMessage(`{}`)}},
						}).Stream(sctx, req)
					}
					if tc.turn2Partial {
						return &blockingEventsStream{
							ctx: sctx,
							events: []core.Event{
								{Type: core.EventTextDelta, Text: "turn2 partial"},
								{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "call-2", Name: "echo_tool", Arguments: json.RawMessage(`{}`)}},
							},
							onEnd: func() { c.Request() },
						}, nil
					}
					c.Request()
					<-sctx.Done()
					return nil, sctx.Err()
				},
			}
			eng := engine.NewEngine(provider, nil)
			if err := eng.RegisterTool(reloadEchoTool{calls: &toolCalls}); err != nil {
				t.Fatal(err)
			}
			rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: eng, systemPrompt: "selected prompt"}
			rt.inputs.Store(&SessionInputSelection{Prompt: "selected prompt"})
			defer rt.Close()

			input := core.UserText("new question")
			input.AuthorID, input.ClientMessageID = "author-alice", "client-recover-1"
			_, err := rt.Run(task, true, false, []core.Message{input}, core.Request{SessionID: sess.ID, Tools: eng.Tools().AllSpecs()})
			if toolCalls.Load() != 1 {
				t.Fatalf("tool executions = %d, want 1", toolCalls.Load())
			}
			var suspension *engine.SuspendedError
			if tc.wantFailClosed {
				if err == nil || errors.As(err, &suspension) {
					t.Fatalf("expected fail-closed non-suspension error, got %v", err)
				}
				after := readCompactedState(t, bg, baseStore, sess.ID)
				if len(rt.history) != len(after.active) || after.tails != before.tails || after.systems != 0 {
					t.Fatalf("fail-closed diverged from durable store: history=%d store=%d tails=%d systems=%d", len(rt.history), len(after.active), after.tails, after.systems)
				}
				return
			}
			if !errors.As(err, &suspension) || !suspension.Continuation.DiscardPartial {
				t.Fatalf("expected DiscardPartial suspension, got %v", err)
			}

			after := readCompactedState(t, bg, baseStore, sess.ID)
			wantLen := len(before.active) + 3 // new user + committed assistant(tool_call) + committed tool result
			if len(after.active) != wantLen || after.tails != before.tails || after.systems != 0 || after.turns != before.turns+1 {
				t.Fatalf("after recovery: len=%d (want %d) tails=%d/%d systems=%d turns=%d/%d",
					len(after.active), wantLen, after.tails, before.tails, after.systems, after.turns, before.turns+1)
			}
			toolRows := 0
			for _, row := range after.active {
				if row.Role == core.RoleTool {
					toolRows++
				}
				if strings.Contains(row.TextContent, "turn2 partial") {
					t.Fatalf("turn2 partial assistant survived: %+v", row)
				}
			}
			if toolRows != 1 || after.active[len(after.active)-1].Role != core.RoleTool {
				t.Fatalf("committed tool result missing or duplicated (count=%d): %+v", toolRows, after.active)
			}
			if len(rt.history) != wantLen || rt.history[len(rt.history)-1].Role != core.RoleTool {
				t.Fatalf("rt.history missing recovered tool result: %+v", rt.history)
			}
		})
	}
}

type finiteEventsStream struct {
	events []core.Event
	idx    int
}

func (s *finiteEventsStream) Recv() (core.Event, error) {
	if s.idx >= len(s.events) {
		return core.Event{}, io.EOF
	}
	ev := s.events[s.idx]
	s.idx++
	return ev, nil
}

func (s *finiteEventsStream) Close() error { return nil }

func TestServeReloadRepairsStaleCommittedAssistantUpdate(t *testing.T) {
	for _, tc := range []struct {
		name           string
		failReplace    bool
		wantFailClosed bool
	}{
		{"repairs-stale-assistant", false, false},
		{"repair-fails-closed", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bg := context.Background()
			baseStore := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
			sess := seedCompactedReloadSession(t, bg, baseStore)
			before := readCompactedState(t, bg, baseStore, sess.ID)

			store := &failToolAddStore{Store: baseStore}
			store.failUpdateStream.Store(2) // fail both responseCompleted and commitCompletedTurn updates
			store.failReplace.Store(tc.failReplace)

			ctx, cancel := context.WithTimeout(bg, 10*time.Second)
			defer cancel()
			c, task, cleanup := newPrivateReloadTask(t, ctx)
			defer cleanup()

			var toolCalls atomic.Int32
			provider := &reloadInterruptProvider{
				MockProvider: mockprovider.NewMockProvider("mock"),
				onStream: func(sctx context.Context, call int, req core.Request) (core.Stream, error) {
					if call == 1 {
						// First text + tool call inserts provisional assistant row; trailing text
						// requires UpdateStreamingMessage at responseCompleted / commitCompletedTurn.
						return &finiteEventsStream{events: []core.Event{
							{Type: core.EventTextDelta, Text: "stale prefix"},
							{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "call-1", Name: "echo_tool", Arguments: json.RawMessage(`{}`)}},
							{Type: core.EventTextDelta, Text: " + final detail"},
						}}, nil
					}
					c.Request()
					<-sctx.Done()
					return nil, sctx.Err()
				},
			}
			eng := engine.NewEngine(provider, nil)
			if err := eng.RegisterTool(reloadEchoTool{calls: &toolCalls}); err != nil {
				t.Fatal(err)
			}
			rt := &serveRuntime{store: store, provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: eng, systemPrompt: "selected prompt"}
			rt.inputs.Store(&SessionInputSelection{Prompt: "selected prompt"})
			defer rt.Close()

			input := core.UserText("new question")
			input.AuthorID, input.ClientMessageID = "author-alice", "client-stale-1"
			_, err := rt.Run(task, true, false, []core.Message{input}, core.Request{SessionID: sess.ID, Tools: eng.Tools().AllSpecs()})
			if toolCalls.Load() != 1 {
				t.Fatalf("tool executions = %d, want 1", toolCalls.Load())
			}
			var suspension *engine.SuspendedError
			if tc.wantFailClosed {
				if err == nil || errors.As(err, &suspension) {
					t.Fatalf("expected fail-closed non-suspension error, got %v", err)
				}
				return
			}
			if !errors.As(err, &suspension) || !suspension.Continuation.DiscardPartial {
				t.Fatalf("expected DiscardPartial suspension, got %v", err)
			}

			after := readCompactedState(t, bg, baseStore, sess.ID)
			wantLen := len(before.active) + 3
			if len(after.active) != wantLen || after.tails != before.tails || after.systems != 0 || after.turns != before.turns+1 {
				t.Fatalf("after repair: len=%d/%d tails=%d/%d systems=%d turns=%d/%d",
					len(after.active), wantLen, after.tails, before.tails, after.systems, after.turns, before.turns+1)
			}
			asstRow := after.active[len(before.active)+1]
			if asstRow.Role != core.RoleAssistant || asstRow.TextContent != "stale prefix + final detail" {
				t.Fatalf("committed assistant stayed stale: %+v", asstRow)
			}
			if after.active[len(after.active)-1].Role != core.RoleTool {
				t.Fatalf("tool result missing after repair: %+v", after.active)
			}
			userRow := after.active[len(before.active)]
			if userRow.AuthorID != "author-alice" || userRow.ClientMessageID != "client-stale-1" {
				t.Fatalf("user metadata lost: %+v", userRow)
			}
		})
	}
}
