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
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestChildBarrierWatchDeliversWhileSiblingRunsAndSupportsNestedHost(t *testing.T) {
	_, store, rt := newAgentWakeFixture(t, mockprovider.NewMockProvider("debug"))
	ctx := core.ContextWithSessionID(context.Background(), "child-parent")
	if err := store.Create(ctx, &session.Session{ID: "child-parent", Provider: "debug", Model: "fast", Origin: session.OriginWeb, Status: session.StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	done := session.AgentRun{ID: "grandchild-done", ParentSessionID: "child-parent", AgentName: "developer", Status: "completed", StopReason: "completed", RunGeneration: 1, Output: "SECRET GRANDCHILD OUTPUT", OwnerInstanceID: "finished", UpdatedAt: time.Now()}
	running := session.AgentRun{ID: "grandchild-running", ParentSessionID: "child-parent", AgentName: "developer", Status: "running", RunGeneration: 1, OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	for _, row := range []session.AgentRun{done, running} {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	watch := session.AgentWatch{
		ID: "watch-child", ParentSessionID: "child-parent", Mode: session.AgentWatchModeAny, Note: "nested watch note",
		State: session.AgentWatchStatePending, CreatedAt: now, UpdatedAt: now,
		Targets: []session.AgentWatchTarget{{ChildSessionID: done.ID, RunGeneration: 1, Position: 0}, {ChildSessionID: running.ID, RunGeneration: 1, Position: 1}},
	}
	if err := store.CreateAgentWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	toolCfg := tools.DefaultToolConfig()
	toolCfg.Enabled = []string{tools.SpawnAgentToolName}
	manager, err := tools.NewToolManager(&toolCfg, &config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	manager.GetSpawnAgentTool().SetRunner(&serveWaitStoreRunner{store: store})
	awaitTool, ok := manager.Registry.Get(tools.AwaitAgentsToolName)
	if !ok {
		t.Fatal("await_agents tool missing")
	}
	awaitCall := func(turnCtx context.Context, note string) core.ToolOutput {
		args, _ := json.Marshal(map[string]any{"agent_ids": []string{"grandchild-running"}, "mode": "any", "note": note})
		out, callErr := awaitTool.Execute(turnCtx, args)
		if callErr != nil {
			t.Fatalf("await_agents error: %v", callErr)
		}
		return out
	}
	env := &cmdRunEnvironment{runtime: rt, store: store, req: runpkg.Request{SessionID: "child-parent", IsSubagent: true}}
	var notices []string
	calls := 0
	_, err = env.runChildLifecycleTurns(ctx, eventSinkFunc(nil), func(turnCtx context.Context, own bool, messages []core.Message, _ core.Request, _ func(core.Event) error) (serveRunResult, error) {
		calls++
		if own {
			// The child's own turn also owns a durable await host.
			out := awaitCall(turnCtx, "own nested watch")
			if out.IsError || !strings.Contains(out.Content, `"status":"pending"`) {
				t.Fatalf("nested own await_agents = %+v", out)
			}
			return serveRunResult{}, nil
		}
		// Lifecycle turns inherit the same supported host marker.
		out := awaitCall(turnCtx, "lifecycle nested watch")
		if out.IsError || !strings.Contains(out.Content, `"status":"pending"`) {
			t.Fatalf("nested lifecycle await_agents = %+v", out)
		}
		for _, message := range messages {
			notices = append(notices, core.MessageText(message))
		}
		return serveRunResult{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(notices) != 1 {
		t.Fatalf("child lifecycle calls=%d notices=%d", calls, len(notices))
	}
	notice := notices[0]
	if strings.Contains(notice, "All subagents") || !strings.Contains(notice, "watch-child") || !strings.Contains(notice, "nested watch note") || !strings.Contains(notice, done.ID) || strings.Contains(notice, "SECRET GRANDCHILD OUTPUT") {
		t.Fatalf("child watch notice = %s", notice)
	}
	watches, err := store.ListAgentWatches(ctx, "child-parent")
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]string{}
	for _, row := range watches {
		states[row.ID] = row.State
	}
	if states["watch-child"] != session.AgentWatchStateNotified {
		t.Fatalf("child watch states = %+v", states)
	}
	storedDone, _ := store.GetAgentRun(ctx, done.ID)
	storedRunning, _ := store.GetAgentRun(ctx, running.ID)
	if storedDone.NotifiedAt.IsZero() || storedRunning.NotifiedAt != (time.Time{}) || !storedRunning.CollectedAt.IsZero() {
		t.Fatalf("after child watch wake done=%+v running=%+v", storedDone, storedRunning)
	}
}
