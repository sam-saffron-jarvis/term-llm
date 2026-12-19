package serve

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type waitThenFailAfterToolProvider struct {
	inner       *mockprovider.MockProvider
	success     *mockprovider.MockProvider
	mu          sync.Mutex
	calls       int
	failed      chan struct{}
	release     chan struct{}
	failedOnce  sync.Once
	releaseOnce sync.Once
}

func (p *waitThenFailAfterToolProvider) Name() string       { return "debug" }
func (p *waitThenFailAfterToolProvider) Credential() string { return "mock" }
func (p *waitThenFailAfterToolProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true}
}
func (p *waitThenFailAfterToolProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.mu.Lock()
	p.calls++
	call := p.calls
	p.mu.Unlock()
	if call <= 2 {
		stream, err := p.inner.Stream(ctx, req)
		if call == 2 {
			p.failedOnce.Do(func() { close(p.failed) })
		}
		return stream, err
	}
	p.releaseOnce.Do(func() {})
	select {
	case <-p.release:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return p.success.Stream(ctx, req)
}

type serveWaitStoreRunner struct{ store session.AgentRunStore }

func (r *serveWaitStoreRunner) RunAgent(context.Context, string, string, int) (tools.SpawnAgentRunResult, error) {
	return tools.SpawnAgentRunResult{}, errors.New("child run not expected")
}
func (r *serveWaitStoreRunner) RunAgentWithCallback(context.Context, string, string, int, string, tools.SubagentEventCallback) (tools.SpawnAgentRunResult, error) {
	return tools.SpawnAgentRunResult{}, errors.New("child run not expected")
}
func (r *serveWaitStoreRunner) AgentRunStore() session.AgentRunStore { return r.store }

func TestAgentWakeFailureAfterWaitPreservesObservationMediaAndRetries(t *testing.T) {
	const childID = "wait-media-child"
	media := core.MediaArtifact{Reference: "0123456789abcdef0123456789abcdef", SourcePath: filepath.Join(t.TempDir(), "draw.png"), MediaType: "image/png"}
	provider := &waitThenFailAfterToolProvider{
		inner:   mockprovider.NewMockProvider("debug").AddToolCall("wait-1", tools.WaitAgentToolName, map[string]any{"agent_ids": []string{childID}, "max_wait": 0}).AddError(errors.New("injected failure after wait")),
		success: mockprovider.NewMockProvider("debug").AddToolCall("wait-2", tools.WaitAgentToolName, map[string]any{"agent_ids": []string{childID}, "max_wait": 0}).AddTextResponse("recovered"),
		failed:  make(chan struct{}),
		release: make(chan struct{}),
	}
	srv, store, rt := newAgentWakeFixtureWithProvider(t, provider)
	run := session.AgentRun{ID: childID, ParentSessionID: "wake-parent", AgentName: "artist", Prompt: "draw", Status: "completed", StopReason: "completed", RunGeneration: 1, NotifyWhenDone: true, NotifyOrigin: tools.QueueAgentOriginWeb, Output: "drawn", Media: []core.MediaArtifact{media}, OwnerInstanceID: "finished", UpdatedAt: time.Now()}
	if err := store.PutAgentRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	cfg := tools.DefaultToolConfig()
	cfg.Enabled = []string{tools.SpawnAgentToolName}
	manager, err := tools.NewToolManager(&cfg, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	spawnTool := manager.GetSpawnAgentTool()
	spawnTool.SetRunner(&serveWaitStoreRunner{store: store})
	waitTool, ok := manager.Registry.Get(tools.WaitAgentToolName)
	if !ok {
		t.Fatal("wait_agent tool missing")
	}
	rt.engine.RegisterTool(waitTool)

	srv.wakeAgentParent("wake-parent")
	select {
	case <-provider.failed:
	case <-time.After(5 * time.Second):
		t.Fatal("wake turn never reached the provider failure after wait")
	}
	// The provider failure must not consume the result or drop media/observations.
	stored, err := store.GetAgentRun(context.Background(), childID)
	if err != nil {
		t.Fatal(err)
	}
	if !stored.CollectedAt.IsZero() || !stored.NotifiedAt.IsZero() {
		t.Fatalf("failed lifecycle turn consumed child: %+v", stored)
	}
	if len(stored.Media) != 1 || stored.Media[0] != media {
		t.Fatalf("failed lifecycle turn lost media: %+v", stored.Media)
	}
	select {
	case <-time.After(100 * time.Millisecond):
	default:
	}
	close(provider.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		row, err := store.GetAgentRun(context.Background(), childID)
		if err == nil && !row.CollectedAt.IsZero() && !row.NotifiedAt.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			provider.mu.Lock()
			calls := provider.calls
			provider.mu.Unlock()
			t.Fatalf("retry did not collect: calls=%d row=%+v err=%v requests=%d", calls, row, err, len(provider.success.RecordedRequests()))
		}
		time.Sleep(20 * time.Millisecond)
	}
	srv.agentWakeWG.Wait()
	stored, err = store.GetAgentRun(context.Background(), childID)
	if err != nil || len(stored.Media) != 1 || stored.Media[0] != media {
		t.Fatalf("recovered run lost media: %+v %v", stored, err)
	}
	if pending, err := tools.PendingAgentEvents(context.Background(), store, "wake-parent"); err != nil || len(pending) != 0 {
		t.Fatalf("retried wake remained pending: %+v %v", pending, err)
	}
	// A second trigger must not synthesize a duplicate stale wake.
	srv.wakeAgentParent("wake-parent")
	srv.agentWakeWG.Wait()
	reqs := provider.success.RecordedRequests()
	if len(reqs) < 2 {
		t.Fatalf("retry provider requests = %d, want tool call plus synthesis", len(reqs))
	}
	foundWaitResult := false
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == tools.WaitAgentToolName && strings.Contains(part.ToolResult.Content, childID) {
				foundWaitResult = true
			}
		}
	}
	if !foundWaitResult {
		t.Fatalf("retry did not observe wait_agent result: %#v", reqs[1].Messages)
	}
}
