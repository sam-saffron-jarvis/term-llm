package serve

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tools/agentctx"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

func newAwaitHostTool(t *testing.T, store session.AgentRunStore) core.Tool {
	t.Helper()
	cfg := tools.DefaultToolConfig()
	cfg.Enabled = []string{tools.SpawnAgentToolName}
	manager, err := tools.NewToolManager(&cfg, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	manager.GetSpawnAgentTool().SetRunner(&serveWaitStoreRunner{store: store})
	awaitTool, ok := manager.Registry.Get(tools.AwaitAgentsToolName)
	if !ok {
		t.Fatal("await_agents tool missing")
	}
	return awaitTool
}

func putRunningWatchTarget(t *testing.T, store *session.SQLiteStore, id string) {
	t.Helper()
	if err := store.PutAgentRun(context.Background(), session.AgentRun{
		ID: id, ParentSessionID: "wake-parent", AgentName: "developer", RunGeneration: 1,
		Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
}

func awaitWatchCall(t *testing.T, tool core.Tool, ctx context.Context, id string) core.ToolOutput {
	t.Helper()
	args, err := json.Marshal(map[string]any{"agent_ids": []string{id}, "mode": "any"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAPIOnlyServeHostDoesNotInstallAwaitWakeOrRegisterWatches(t *testing.T) {
	srv, store, _ := newAgentWakeFixture(t, mockprovider.NewMockProvider("debug"))
	srv.cfg.ui = false
	rt, err := srv.createRequestRuntime(context.Background(), serveRuntimeRequest{SessionID: "wake-parent"})
	if err != nil {
		t.Fatal(err)
	}
	if rt.completionWake != nil {
		t.Fatal("API-only runtime installed a web wake callback without a UI delivery host")
	}
	runCtx := withResponseRunContext(core.ContextWithSessionID(context.Background(), "wake-parent"), &responseRun{id: "resp_api", sessionID: "wake-parent"})
	prepared, _, _ := rt.prepareRunContext(runCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentctx.CompletionWake(prepared) != nil || agentwake.HostSupported(prepared, false) {
		t.Fatal("API-only run advertised await_agents capability without wake delivery")
	}
	putRunningWatchTarget(t, store, "api-child")
	out := awaitWatchCall(t, newAwaitHostTool(t, store), prepared, "api-child")
	if !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("API-only await_agents = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 0 {
		t.Fatalf("API-only await_agents registered watches=%+v err=%v", watches, err)
	}
}

func TestWebAwaitHostRequiresStreamedResponseRunOwnership(t *testing.T) {
	srv, store, _ := newAgentWakeFixture(t, mockprovider.NewMockProvider("debug"))
	rt, err := srv.createRequestRuntime(context.Background(), serveRuntimeRequest{SessionID: "wake-parent"})
	if err != nil {
		t.Fatal(err)
	}
	if rt.completionWake == nil {
		t.Fatal("Web UI runtime lacks parent wake ownership")
	}
	putRunningWatchTarget(t, store, "web-child")
	awaitTool := newAwaitHostTool(t, store)

	// stream:false runs outside the response-run active slot, so no await host
	// or completion wake may be installed and registration must reject.
	syncCtx := core.ContextWithSessionID(context.Background(), "wake-parent")
	syncPrepared, _, _ := rt.prepareRunContext(syncCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentctx.CompletionWake(syncPrepared) != nil || agentwake.HostSupported(syncPrepared, false) {
		t.Fatal("non-streaming web response installed an unowned await_agents wake host")
	}
	if out := awaitWatchCall(t, awaitTool, syncPrepared, "web-child"); !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("non-streaming web await_agents = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 0 {
		t.Fatalf("non-streaming await_agents registered watches=%+v err=%v", watches, err)
	}

	// A streamed response run owns activeRunID and can register durable watches.
	run := &responseRun{id: "resp_stream", sessionID: "wake-parent"}
	streamCtx := withResponseRunContext(core.ContextWithSessionID(context.Background(), "wake-parent"), run)
	streamPrepared, _, _ := rt.prepareRunContext(streamCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentctx.CompletionWake(streamPrepared) == nil || !agentwake.HostSupported(streamPrepared, false) {
		t.Fatal("streamed web response did not advertise await_agents host")
	}
	if out := awaitWatchCall(t, awaitTool, streamPrepared, "web-child"); out.IsError || !strings.Contains(out.Content, `"status":"pending"`) {
		t.Fatalf("streamed web await_agents = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 1 {
		t.Fatalf("streamed await_agents watches=%+v err=%v", watches, err)
	}

	// A response run belonging to another session cannot authorize this parent.
	otherCtx := withResponseRunContext(core.ContextWithSessionID(context.Background(), "wake-parent"), &responseRun{id: "resp_other", sessionID: "other-session"})
	otherPrepared, _, _ := rt.prepareRunContext(otherCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentwake.HostSupported(otherPrepared, false) {
		t.Fatal("foreign response run authorized await_agents for this parent")
	}
}

func TestAgentWakeDefersToAdmittedSynchronousParent(t *testing.T) {
	provider := mockprovider.NewMockProvider("debug").AddTextResponse("should not run")
	srv, store, rt := newAgentWakeFixture(t, provider)
	putWakeRun(t, store, "completed")
	rt.admittedActivity.Add(1)
	defer rt.admittedActivity.Add(-1)
	if srv.deliverAgentWake("wake-parent") {
		t.Fatal("wake treated an active synchronous parent as retryable without testing contention")
	}
	if provider.CurrentTurn() != 0 || srv.responseRuns.activeRunID("wake-parent") != "" {
		t.Fatalf("synchronous parent raced competing wake: turns=%d active=%q", provider.CurrentTurn(), srv.responseRuns.activeRunID("wake-parent"))
	}
}
