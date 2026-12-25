package serve

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type telegramCheckpointProvider struct {
	*mockprovider.MockProvider
	coordinator *restart.Coordinator
	requested   atomic.Bool
}

func (p *telegramCheckpointProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	stream, err := p.MockProvider.Stream(ctx, req)
	if p.requested.CompareAndSwap(false, true) {
		p.coordinator.Request()
	}
	return stream, err
}

type telegramCheckpointTool struct{ calls atomic.Int32 }

func (*telegramCheckpointTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "checkpoint_effect", Schema: map[string]any{"type": "object"}}
}
func (*telegramCheckpointTool) Preview(json.RawMessage) string { return "effect" }
func (t *telegramCheckpointTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	t.calls.Add(1)
	return core.TextOutput("done"), nil
}

func TestTelegramContinuationPreservesMessageAndDoesNotDuplicateUserTurn(t *testing.T) {
	old := restart.Default
	c := &restart.Coordinator{}
	restart.Default = c
	defer func() { restart.Default = old }()
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "telegram.db")})
	must.NoErr(t, err)
	defer store.Close()
	provider := &telegramCheckpointProvider{MockProvider: mockprovider.NewMockProvider("mock").AddTurn(mockprovider.MockTurn{Text: "Hello", Usage: core.Usage{InputTokens: 11, OutputTokens: 7}, ToolCalls: []core.ToolCall{{ID: "one", Name: "checkpoint_effect", Arguments: json.RawMessage(`{}`)}}}).AddTextResponse("finished"), coordinator: c}
	tool := &telegramCheckpointTool{}
	registry := engine.NewToolRegistry()
	registry.Register(tool)
	mgr := &telegramSessionMgr{store: store, sessions: make(map[int64]*telegramSession), settings: Settings{MaxTurns: 5, Store: store, NewSession: func(context.Context) (*SessionRuntime, error) {
		return &SessionRuntime{Engine: engine.NewEngine(provider, registry), Provider: provider, ProviderName: "mock", ModelName: "fixture"}, nil
	}}}
	sess, err := mgr.getOrCreate(context.Background(), 42)
	must.NoErr(t, err)
	bot := &fakeBotSender{nextID: 1}
	ctx, release, err := c.Root(context.Background())
	must.NoErr(t, err)
	defer release()
	stop, err := c.Bind(context.Background(), func(context.Context) error { return errors.New("fixture exec failure") })
	must.NoErr(t, err)
	defer stop()
	must.NoErr(t, mgr.streamReply(ctx, bot, sess, 42, core.UserText("work")))
	mgr.mu.Lock()
	saved := mgr.pendingReload[42]
	delete(mgr.pendingReload, 42)
	mgr.mu.Unlock()
	if saved == nil || saved.Engine == nil || len(saved.Engine.Pending) != 1 || saved.MessageID != 1 || tool.calls.Load() != 0 {
		t.Fatalf("invalid suspended delivery: %+v tools=%d", saved, tool.calls.Load())
	}
	release()
	waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	must.NoErr(t, c.WaitReady(waitCtx))
	resumeCtx, releaseResume, err := c.Root(context.Background())
	must.NoErr(t, err)
	defer releaseResume()
	must.NoErr(t, mgr.streamReplyContinuation(resumeCtx, bot, sess, 42, core.Message{}, nil, saved))
	if tool.calls.Load() != 1 {
		t.Fatal("tool replayed", tool.calls.Load())
	}
	placeholders := 0
	for _, text := range bot.allTexts() {
		if text == "⏳" {
			placeholders++
		}
	}
	if placeholders != 1 || !strings.Contains(bot.lastText(), "Hello") || !strings.Contains(bot.lastText(), "finished") {
		t.Fatal("delivery was duplicated or lost", placeholders, bot.allTexts())
	}
	messages, err := store.GetMessages(context.Background(), sess.meta.ID, 0, 0)
	must.NoErr(t, err)
	users := 0
	for _, msg := range messages {
		if msg.Role == core.RoleUser {
			users++
		}
	}
	meta, err := store.Get(context.Background(), sess.meta.ID)
	must.NoErr(t, err)
	if users != 1 || meta.UserTurns != 1 || meta.ToolCalls != 1 || meta.InputTokens < 11 {
		t.Fatalf("duplicated/lost persisted progress: users=%d meta=%+v", users, meta)
	}
}

func TestTelegramResumeErrorDoesNotExposeProviderDetails(t *testing.T) {
	const secret = "synthetic-provider-secret"
	mgr := &telegramSessionMgr{
		pendingReload: map[int64]*telegramContinuation{42: {Engine: &core.Continuation{}}},
		sessions:      make(map[int64]*telegramSession),
		settings: Settings{NewSession: func(context.Context) (*SessionRuntime, error) {
			return nil, errors.New("provider URL contains " + secret)
		}},
	}
	bot := &fakeBotSender{}
	must.NoErr(t, mgr.resumeTelegramContinuations(context.Background(), bot))
	deadline := time.After(time.Second)
	for len(bot.allTexts()) == 0 {
		select {
		case <-deadline:
			t.Fatal("resume failure was not reported")
		case <-time.After(time.Millisecond):
		}
	}
	texts := bot.allTexts()
	if len(texts) != 1 || texts[0] != "The interrupted response could not resume after process replacement." {
		t.Fatalf("unexpected public resume error: %q", texts)
	}
}
