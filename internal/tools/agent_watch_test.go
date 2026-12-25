package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func newWatchToolStore(t *testing.T, parent string) *session.SQLiteStore {
	t.Helper()
	store := sessiontest.New(t)
	must.NoErr(t, store.Create(context.Background(), &session.Session{ID: parent, Provider: "test", Model: "test", Origin: session.OriginWeb, Status: session.StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	return store
}

func newWatchTool(t *testing.T, store *session.SQLiteStore) *SpawnAgentTool {
	t.Helper()
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 2, MaxDepth: 2}, 0)
	tool.SetRunner(&persistentLifecycleRunner{lifecycleRunner: &lifecycleRunner{}, store: store})
	return tool
}

func watchResult(t *testing.T, out core.ToolOutput) map[string]any {
	t.Helper()
	if out.IsError {
		t.Fatalf("watch failed: %s", out.Content)
	}
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out.Content), &rows); err != nil || len(rows) == 0 || len(out.Media) != 0 {
		t.Fatalf("watch result = %s: %v", out.Content, err)
	}
	for _, row := range rows {
		if row["watch_id"] != rows[0]["watch_id"] || row["status_only"] != true || row["agent_id"] == nil || row["status"] == nil || row["output"] != nil || row["error"] != nil {
			t.Fatalf("watch did not return a status-only agent row: %+v", row)
		}
	}
	return rows[0]
}

func TestWaitAgentWatchRegistersExactWatchAndReportsReadiness(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := context.Background()
	for _, row := range []session.AgentRun{
		{ID: "child-a", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 3, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "child-b", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 2, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	} {
		must.NoErr(t, store.PutAgentRun(ctx, row))
	}
	tool := newWatchTool(t, store)
	wait := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	parentCtx := core.ContextWithSessionID(ctx, "parent")
	args := `{"agent_ids":["child-a","child-b"],"mode":"watch","return_when":"any","max_wait":null,"note":"  keep this  "}`
	if out := lifecycleCall(t, wait, parentCtx, args); !out.IsError || !strings.Contains(out.Content, "automatic parent wake") {
		t.Fatalf("unsupported host watch = %+v", out)
	}
	ctx = ContextWithAgentWatchHost(parentCtx)
	ctx = ContextWithQueueAgentOrigin(ctx, QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "parent", ResponseID: "resp_1"})
	result := watchResult(t, lifecycleCall(t, wait, ctx, args))
	if result["watch_status"] != "pending" || result["return_when"] != "any" || result["note"] != "  keep this  " {
		t.Fatalf("watch receipt = %+v", result)
	}
	watchID, _ := result["watch_id"].(string)
	if watchID == "" {
		t.Fatalf("watch receipt lacks watch id: %+v", result)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 {
		t.Fatalf("watches = %+v err=%v", watches, err)
	}
	watch := watches[0]
	if watch.ID != watchID || watch.Mode != session.AgentWatchModeAny || watch.Note != "  keep this  " || watch.ParentResponseID != "resp_1" || watch.State != session.AgentWatchStatePending {
		t.Fatalf("stored watch = %+v", watch)
	}
	if len(watch.Targets) != 2 || watch.Targets[0].ChildSessionID != "child-a" || watch.Targets[0].RunGeneration != 3 || watch.Targets[1].ChildSessionID != "child-b" || watch.Targets[1].RunGeneration != 2 {
		t.Fatalf("watch targets = %+v", watch.Targets)
	}
	for _, invalid := range []string{
		`{"agent_ids":["child-a"],"mode":"watch","return_when":"some"}`,
		`{"agent_ids":["child-a","child-a"],"mode":"watch"}`,
		`{"agent_ids":[]}`,
		`{"agent_ids":["child-a"],"mode":"watch","note":"` + strings.Repeat("x", 1001) + `"}`,
	} {
		if out := lifecycleCall(t, wait, ctx, invalid); !out.IsError {
			t.Fatalf("invalid watch %s = %+v", invalid, out)
		}
	}
	// Any resolves on A while unrelated sibling B keeps running.
	rowA, err := store.GetAgentRun(ctx, "child-a")
	must.NoErr(t, err)
	rowA.Status, rowA.StopReason, rowA.UpdatedAt = "completed", "completed", time.Now()
	must.NoErr(t, store.PutAgentRun(ctx, rowA))
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || len(wake.Events) != 1 || wake.Events[0].ID != "child-a" || wake.Barrier || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("pending watch wake = %+v err=%v", wake, err)
	}
	msg := core.MessageText(AgentLifecycleMessage(wake.Events, wake.Barrier, AgentWatchList(wake.Watches)...))
	if !strings.Contains(msg, watchID) || !strings.Contains(msg, "keep this") || !strings.Contains(msg, `"return_when":"any"`) {
		t.Fatalf("watch lifecycle notice lacks compact metadata: %s", msg)
	}
	must.NoErr(t, AcknowledgeAgentWake(ctx, store, "parent", wake.Events, AgentWatchClaims(wake.Watches)))
	watches, err = store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 || watches[0].State != session.AgentWatchStateNotified || watches[0].NotifiedAt.IsZero() {
		t.Fatalf("acknowledged watch = %+v err=%v", watches, err)
	}
	// B later completes into the barrier without reviving the satisfied watch.
	rowB, err := store.GetAgentRun(ctx, "child-b")
	must.NoErr(t, err)
	rowB.Status, rowB.StopReason, rowB.UpdatedAt = "completed", "completed", time.Now()
	must.NoErr(t, store.PutAgentRun(ctx, rowB))
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil || !wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "child-b" || len(wake.Watches) != 0 {
		t.Fatalf("later barrier wake = %+v err=%v", wake, err)
	}
}

func TestWaitAgentWatchSettledDoesNotInstructYield(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), "parent"))
	must.NoErr(t, store.PutAgentRun(ctx, session.AgentRun{ID: "collected-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", CollectedAt: time.Now(), OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}))
	tool := newWatchTool(t, store)
	wait := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	result := watchResult(t, lifecycleCall(t, wait, ctx, `{"agent_ids":["collected-child"],"mode":"watch","return_when":"any"}`))
	if result["watch_status"] != "settled" {
		t.Fatalf("watch settled receipt = %+v", result)
	}
	next, _ := result["next"].(string)
	if strings.Contains(strings.ToLower(next), "yield") || !strings.Contains(next, "no wake") || !strings.Contains(next, "proceed") {
		t.Fatalf("settled watch next still instructs waiting: %q", next)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 0 {
		t.Fatalf("settled watch not retired: %+v err=%v", watches, err)
	}
}

func TestWaitAgentWatchFailFastCoalescesAndRetiresStaleWatches(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), "parent"))
	for _, row := range []session.AgentRun{
		{ID: "failed-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "failed", StopReason: "error", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "running-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	} {
		must.NoErr(t, store.PutAgentRun(ctx, row))
	}
	tool := newWatchTool(t, store)
	wait := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	result := watchResult(t, lifecycleCall(t, wait, ctx, `{"agent_ids":["failed-child","running-child"],"mode":"watch","fail_fast":true,"note":"stop on error"}`))
	if result["watch_status"] != "ready" || result["status"] != "failed" || !strings.Contains(result["next"].(string), "yield") {
		t.Fatalf("fail-fast receipt = %+v", result)
	}
	watchID := result["watch_id"].(string)
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "failed-child" || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("fail-fast wake = %+v err=%v", wake, err)
	}
	must.NoErr(t, AcknowledgeAgentWake(ctx, store, "parent", wake.Events, AgentWatchClaims(wake.Watches)))
	// A stale target generation retires the whole pending watch instead of
	// allowing a later completion to wake for an old registration.
	row := session.AgentRun{ID: "advanced-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	must.NoErr(t, store.PutAgentRun(ctx, row))
	stale := watchResult(t, lifecycleCall(t, wait, ctx, `{"agent_ids":["advanced-child"],"mode":"watch"}`))
	staleID := stale["watch_id"].(string)
	row.RunGeneration, row.Status, row.StopReason, row.UpdatedAt = 2, "completed", "completed", time.Now()
	must.NoErr(t, store.PutAgentRun(ctx, row))
	wake, err = PendingAgentWake(ctx, store, "parent")
	must.NoErr(t, err)
	if len(wake.Watches) != 0 {
		t.Fatalf("stale watch survived generation advance: %+v", wake.Watches)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	must.NoErr(t, err)
	for _, watch := range watches {
		if watch.ID == staleID {
			t.Fatalf("stale watch %s was not retired: %+v", staleID, watch)
		}
	}
	// Collected ready targets retire too: no wake event can ever back the claim.
	done := session.AgentRun{ID: "collected-child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	must.NoErr(t, store.PutAgentRun(ctx, done))
	collected := watchResult(t, lifecycleCall(t, wait, ctx, `{"agent_ids":["collected-child"],"mode":"watch","return_when":"any"}`))
	collectedID := collected["watch_id"].(string)
	must.NoErr(t, store.CollectAgentRunGeneration(ctx, done.ID, 1, time.Now()))
	wake, err = PendingAgentWake(ctx, store, "parent")
	must.NoErr(t, err)
	for _, match := range wake.Watches {
		if match.Watch.ID == collectedID {
			t.Fatalf("watch on collected target was offered: %+v", match)
		}
	}
}

func TestPendingAgentWakeCoalescesEagerBarrierAndWatchEvents(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), "parent"))
	rows := []session.AgentRun{
		{ID: "done", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", NotifyOrigin: QueueAgentOriginWeb, NotifyWhenDone: true, OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
		{ID: "running", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()},
	}
	for _, row := range rows {
		must.NoErr(t, store.PutAgentRun(ctx, row))
	}
	tool := newWatchTool(t, store)
	wait := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	registered := watchResult(t, lifecycleCall(t, wait, ctx, `{"agent_ids":["done"],"mode":"watch","return_when":"any","note":"collect after eager"}`))
	watchID := registered["watch_id"].(string)
	wake, err := PendingAgentWake(ctx, store, "parent")
	if err != nil || wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != "done" || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("eager+watch coalescing = %+v err=%v", wake, err)
	}
	// Once the sibling settles the barrier carries both events, deduped, while
	// the still-pending watch travels in the same admission.
	running, err := store.GetAgentRun(ctx, "running")
	must.NoErr(t, err)
	running.Status, running.StopReason, running.UpdatedAt = "completed", "completed", time.Now()
	must.NoErr(t, store.PutAgentRun(ctx, running))
	wake, err = PendingAgentWake(ctx, store, "parent")
	if err != nil || !wake.Barrier || len(wake.Events) != 2 || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != watchID {
		t.Fatalf("barrier+eager+watch coalescing = %+v err=%v", wake, err)
	}
}

func TestWaitAgentWatchAnySkipsObservedAndProvisionallyCollectedTargets(t *testing.T) {
	for _, observed := range []string{"collected", "notified", "provisional"} {
		t.Run(observed, func(t *testing.T) {
			store := newWatchToolStore(t, "parent")
			ctx := ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), "parent"))
			now := time.Now()
			a := session.AgentRun{ID: "a", ParentSessionID: "parent", RunGeneration: 1, Status: "completed", Output: "do not repeat", UpdatedAt: now}
			b := session.AgentRun{ID: "b", ParentSessionID: "parent", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: now}
			if observed == "collected" {
				a.CollectedAt = now
			} else if observed == "notified" {
				a.NotifiedAt = now
			}
			for _, row := range []session.AgentRun{a, b} {
				must.NoErr(t, store.PutAgentRun(ctx, row))
			}
			wait := &agentControlTool{name: WaitAgentToolName, spawn: newWatchTool(t, store)}
			callCtx := ctx
			if observed == "provisional" {
				callCtx, _ = WithAgentCollectionScope(ctx)
				collect := `{"agent_ids":["a"]}`
				for range 2 { // Rereading the output must not commit provisional collection.
					if out := lifecycleCall(t, wait, callCtx, collect); out.IsError || !strings.Contains(out.Content, a.Output) {
						t.Fatalf("collect = %+v", out)
					}
				}
				if stored, err := store.GetAgentRun(ctx, a.ID); err != nil || !stored.CollectedAt.IsZero() {
					t.Fatalf("provisional collection became durable: %+v, %v", stored, err)
				}
			}
			result := watchResult(t, lifecycleCall(t, wait, callCtx, `{"agent_ids":["a","b"],"mode":"watch","return_when":"any"}`))
			if result["status"] != "completed" || result["watch_status"] != "pending" {
				t.Fatalf("any watch must wait for the unobserved sibling: %+v", result)
			}
			must.NoErr(t, CommitAgentCollections(callCtx, store))
			b.Status = "completed"
			must.NoErr(t, store.PutAgentRun(ctx, b))
			matches, err := PendingAgentWatches(ctx, store, "parent")
			if err != nil || len(matches) != 1 || len(matches[0].Events) != 1 || matches[0].Events[0].ID != "b" {
				t.Fatalf("any watch events = %+v, %v", matches, err)
			}
		})
	}
}
