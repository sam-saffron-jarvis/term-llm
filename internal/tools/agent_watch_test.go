package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

func newWatchToolStore(t *testing.T, parent string) *session.SQLiteStore {
	t.Helper()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	if err := store.Create(context.Background(), &session.Session{ID: parent, Provider: "test", Model: "test", Origin: session.OriginWeb, Status: session.StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return store
}

func newWatchTool(t *testing.T, store *session.SQLiteStore) *SpawnAgentTool {
	t.Helper()
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 2, MaxDepth: 2}, 0)
	tool.SetRunner(&persistentLifecycleRunner{lifecycleRunner: &lifecycleRunner{}, store: store})
	return tool
}

func awaitResult(t *testing.T, out core.ToolOutput) map[string]any {
	t.Helper()
	if out.IsError {
		t.Fatalf("await failed: %s", out.Content)
	}
	var result map[string]any
	if err := json.Unmarshal([]byte(out.Content), &result); err != nil {
		t.Fatalf("await result = %s: %v", out.Content, err)
	}
	return result
}

func TestAwaitAgentsRegistersExactWatchAndReportsReadiness(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := context.Background()
	for _, row := range []session.AgentRun{
		{ID: "child-a", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 3, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "child-b", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 2, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	} {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	tool := newWatchTool(t, store)
	await := &agentControlTool{name: AwaitAgentsToolName, spawn: tool}
	parentCtx := core.ContextWithSessionID(ctx, "parent")
	args := `{"agent_ids":["child-a","child-b"],"mode":"any","fail_fast":true,"note":"  keep this  "}`
	if out := lifecycleCall(t, await, parentCtx, args); !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("unsupported host await = %+v", out)
	}
	ctx = ContextWithAgentAwaitHost(parentCtx)
	ctx = ContextWithQueueAgentOrigin(ctx, QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "parent", ResponseID: "resp_1"})
	result := awaitResult(t, lifecycleCall(t, await, ctx, args))
	if result["status"] != "pending" || result["mode"] != "any" || result["fail_fast"] != true || result["note"] != "  keep this  " {
		t.Fatalf("await receipt = %+v", result)
	}
	watchID, _ := result["watch_id"].(string)
	if watchID == "" {
		t.Fatalf("await receipt lacks watch id: %+v", result)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 {
		t.Fatalf("watches = %+v err=%v", watches, err)
	}
	watch := watches[0]
	if watch.ID != watchID || watch.Mode != session.AgentWatchModeAny || !watch.FailFast || watch.Note != "  keep this  " || watch.ParentResponseID != "resp_1" || watch.State != session.AgentWatchStatePending {
		t.Fatalf("stored watch = %+v", watch)
	}
	if len(watch.Targets) != 2 || watch.Targets[0].ChildSessionID != "child-a" || watch.Targets[0].RunGeneration != 3 || watch.Targets[1].ChildSessionID != "child-b" || watch.Targets[1].RunGeneration != 2 {
		t.Fatalf("watch targets = %+v", watch.Targets)
	}
	for _, invalid := range []string{
		`{"agent_ids":["child-a"],"mode":"some"}`,
		`{"agent_ids":["child-a","child-a"]}`,
		`{"agent_ids":[]}`,
		`{"agent_ids":["child-a"],"note":"` + strings.Repeat("x", MaxAwaitAgentsNoteRunes+1) + `"}`,
	} {
		if out := lifecycleCall(t, await, ctx, invalid); !out.IsError {
			t.Fatalf("invalid await %s = %+v", invalid, out)
		}
	}
	// Any resolves on A while unrelated sibling B keeps running.
	rowA, err := store.GetAgentRun(ctx, "child-a")
	if err != nil {
		t.Fatal(err)
	}
	rowA.Status, rowA.StopReason, rowA.UpdatedAt = "completed", "completed", time.Now()
	if err := store.PutAgentRun(ctx, rowA); err != nil {
		t.Fatal(err)
	}
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || len(wake.Events) != 1 || wake.Events[0].ID != "child-a" || wake.Barrier || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("pending watch wake = %+v err=%v", wake, err)
	}
	msg := core.MessageText(AgentLifecycleMessage(wake.Events, wake.Barrier, AgentWatchList(wake.Watches)...))
	if !strings.Contains(msg, watchID) || !strings.Contains(msg, "keep this") || !strings.Contains(msg, `"mode":"any"`) {
		t.Fatalf("watch lifecycle notice lacks compact metadata: %s", msg)
	}
	if err := AcknowledgeAgentWake(ctx, store, "parent", wake.Events, AgentWatchClaims(wake.Watches)); err != nil {
		t.Fatal(err)
	}
	watches, err = store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 || watches[0].State != session.AgentWatchStateNotified || watches[0].NotifiedAt.IsZero() {
		t.Fatalf("acknowledged watch = %+v err=%v", watches, err)
	}
	// B later completes into the barrier without reviving the satisfied watch.
	rowB, err := store.GetAgentRun(ctx, "child-b")
	if err != nil {
		t.Fatal(err)
	}
	rowB.Status, rowB.StopReason, rowB.UpdatedAt = "completed", "completed", time.Now()
	if err := store.PutAgentRun(ctx, rowB); err != nil {
		t.Fatal(err)
	}
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil || !wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "child-b" || len(wake.Watches) != 0 {
		t.Fatalf("later barrier wake = %+v err=%v", wake, err)
	}
}

func TestAwaitAgentsSettledDoesNotInstructYield(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentAwaitHost(core.ContextWithSessionID(context.Background(), "parent"))
	if err := store.PutAgentRun(ctx, session.AgentRun{ID: "collected-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", CollectedAt: time.Now(), OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	tool := newWatchTool(t, store)
	await := &agentControlTool{name: AwaitAgentsToolName, spawn: tool}
	result := awaitResult(t, lifecycleCall(t, await, ctx, `{"agent_ids":["collected-child"],"mode":"any"}`))
	if result["status"] != "settled" {
		t.Fatalf("await settled receipt = %+v", result)
	}
	next, _ := result["next"].(string)
	if strings.Contains(strings.ToLower(next), "yield") || !strings.Contains(next, "no wake") || !strings.Contains(next, "proceed") {
		t.Fatalf("settled await next still instructs waiting: %q", next)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 0 {
		t.Fatalf("settled watch not retired: %+v err=%v", watches, err)
	}
}

func TestAwaitAgentsFailFastCoalescesAndRetiresStaleWatches(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentAwaitHost(core.ContextWithSessionID(context.Background(), "parent"))
	for _, row := range []session.AgentRun{
		{ID: "failed-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "failed", StopReason: "error", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "running-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	} {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	tool := newWatchTool(t, store)
	await := &agentControlTool{name: AwaitAgentsToolName, spawn: tool}
	result := awaitResult(t, lifecycleCall(t, await, ctx, `{"agent_ids":["failed-child","running-child"],"mode":"all","fail_fast":true,"note":"stop on error"}`))
	watchID := result["watch_id"].(string)
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "failed-child" || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("fail-fast wake = %+v err=%v", wake, err)
	}
	if err := AcknowledgeAgentWake(ctx, store, "parent", wake.Events, AgentWatchClaims(wake.Watches)); err != nil {
		t.Fatal(err)
	}
	// A stale target generation retires the whole pending watch instead of
	// allowing a later completion to wake for an old registration.
	row := session.AgentRun{ID: "advanced-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	if err := store.PutAgentRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	stale := awaitResult(t, lifecycleCall(t, await, ctx, `{"agent_ids":["advanced-child"],"mode":"all"}`))
	staleID := stale["watch_id"].(string)
	row.RunGeneration, row.Status, row.StopReason, row.UpdatedAt = 2, "completed", "completed", time.Now()
	if err := store.PutAgentRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil {
		t.Fatal(err)
	}
	if len(wake.Watches) != 0 {
		t.Fatalf("stale watch survived generation advance: %+v", wake.Watches)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil {
		t.Fatal(err)
	}
	for _, watch := range watches {
		if watch.ID == staleID {
			t.Fatalf("stale watch %s was not retired: %+v", staleID, watch)
		}
	}
	// Collected ready targets retire too: no wake event can ever back the claim.
	done := session.AgentRun{ID: "collected-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	if err := store.PutAgentRun(ctx, done); err != nil {
		t.Fatal(err)
	}
	collected := awaitResult(t, lifecycleCall(t, await, ctx, `{"agent_ids":["collected-child"],"mode":"any"}`))
	collectedID := collected["watch_id"].(string)
	if err := store.CollectAgentRunGeneration(ctx, done.ID, 1, time.Now()); err != nil {
		t.Fatal(err)
	}
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil {
		t.Fatal(err)
	}
	for _, match := range wake.Watches {
		if match.Watch.ID == collectedID {
			t.Fatalf("watch on collected target was offered: %+v", match)
		}
	}
}

func TestPendingAgentWakeCoalescesEagerBarrierAndWatchEvents(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentAwaitHost(core.ContextWithSessionID(context.Background(), "parent"))
	rows := []session.AgentRun{
		{ID: "done", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", NotifyOrigin: QueueAgentOriginWeb, NotifyWhenDone: true, OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "running", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	}
	for _, row := range rows {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	tool := newWatchTool(t, store)
	await := &agentControlTool{name: AwaitAgentsToolName, spawn: tool}
	registered := awaitResult(t, lifecycleCall(t, await, ctx, `{"agent_ids":["done"],"mode":"any","note":"collect after eager"}`))
	watchID := registered["watch_id"].(string)
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "done" || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("eager+watch coalescing = %+v err=%v", wake, err)
	}
	// Once the sibling settles the barrier carries both events, deduped, while
	// the still-pending watch travels in the same admission.
	running, err := store.GetAgentRun(ctx, "running")
	if err != nil {
		t.Fatal(err)
	}
	running.Status, running.StopReason, running.UpdatedAt = "completed", "completed", time.Now()
	if err := store.PutAgentRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil || !wake.Barrier || len(wake.Events) != 2 || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("barrier+eager+watch coalescing = %+v err=%v", wake, err)
	}
}
