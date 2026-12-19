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

func newWatchHostTool(t *testing.T, store session.AgentRunStore) core.Tool {
	t.Helper()
	cfg := tools.DefaultToolConfig()
	cfg.Enabled = []string{tools.SpawnAgentToolName}
	manager, err := tools.NewToolManager(&cfg, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	manager.GetSpawnAgentTool().SetRunner(&serveWaitStoreRunner{store: store})
	waitTool, ok := manager.Registry.Get(tools.WaitAgentToolName)
	if !ok {
		t.Fatal("wait_agent tool missing")
	}
	return waitTool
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

func callWaitWatch(t *testing.T, tool core.Tool, ctx context.Context, id string) core.ToolOutput {
	t.Helper()
	args, err := json.Marshal(map[string]any{"agent_ids": []string{id}, "mode": "watch", "return_when": "any"})
	if err != nil {
		t.Fatal(err)
	}
	out, err := tool.Execute(ctx, args)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestAPIOnlyServeHostDoesNotInstallWatchWakeOrRegisterWatches(t *testing.T) {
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
		t.Fatal("API-only run advertised wait_agent watch capability without wake delivery")
	}
	putRunningWatchTarget(t, store, "api-child")
	out := callWaitWatch(t, newWatchHostTool(t, store), prepared, "api-child")
	if !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("API-only wait_agent watch = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 0 {
		t.Fatalf("API-only wait_agent watch registered watches=%+v err=%v", watches, err)
	}
}

func TestWebWatchHostRequiresStreamedResponseRunOwnership(t *testing.T) {
	srv, store, _ := newAgentWakeFixture(t, mockprovider.NewMockProvider("debug"))
	rt, err := srv.createRequestRuntime(context.Background(), serveRuntimeRequest{SessionID: "wake-parent"})
	if err != nil {
		t.Fatal(err)
	}
	if rt.completionWake == nil {
		t.Fatal("Web UI runtime lacks parent wake ownership")
	}
	putRunningWatchTarget(t, store, "web-child")
	waitTool := newWatchHostTool(t, store)

	// stream:false runs outside the response-run active slot, so no watch host
	// or completion wake may be installed and registration must reject.
	syncCtx := core.ContextWithSessionID(context.Background(), "wake-parent")
	syncPrepared, _, _ := rt.prepareRunContext(syncCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentctx.CompletionWake(syncPrepared) != nil || agentwake.HostSupported(syncPrepared, false) {
		t.Fatal("non-streaming web response installed an unowned wait_agent watch wake host")
	}
	if out := callWaitWatch(t, waitTool, syncPrepared, "web-child"); !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("non-streaming web wait_agent watch = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 0 {
		t.Fatalf("non-streaming wait_agent watch registered watches=%+v err=%v", watches, err)
	}

	// A streamed response run owns activeRunID and can register durable watches.
	run := &responseRun{id: "resp_stream", sessionID: "wake-parent"}
	streamCtx := withResponseRunContext(core.ContextWithSessionID(context.Background(), "wake-parent"), run)
	streamPrepared, _, _ := rt.prepareRunContext(streamCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentctx.CompletionWake(streamPrepared) == nil || !agentwake.HostSupported(streamPrepared, false) {
		t.Fatal("streamed web response did not advertise wait_agent watch host")
	}
	if out := callWaitWatch(t, waitTool, streamPrepared, "web-child"); out.IsError || !strings.Contains(out.Content, `"watch_status":"pending"`) {
		t.Fatalf("streamed web wait_agent watch = %+v", out)
	}
	if watches, err := store.ListAgentWatches(context.Background(), "wake-parent"); err != nil || len(watches) != 1 {
		t.Fatalf("streamed wait_agent watch watches=%+v err=%v", watches, err)
	}

	// A response run belonging to another session cannot authorize this parent.
	otherCtx := withResponseRunContext(core.ContextWithSessionID(context.Background(), "wake-parent"), &responseRun{id: "resp_other", sessionID: "other-session"})
	otherPrepared, _, _ := rt.prepareRunContext(otherCtx, tools.CollaborativeShellRunBinding{}, &core.Request{SessionID: "wake-parent"})
	if agentwake.HostSupported(otherPrepared, false) {
		t.Fatal("foreign response run authorized wait_agent watch for this parent")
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
