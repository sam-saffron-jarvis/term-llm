package serve

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestAgentWatchAllWakesWebForBothTargetsWhileSiblingRuns(t *testing.T) {
	provider := mockprovider.NewMockProvider("debug").
		AddTextResponse("watch wake handled").
		AddTextResponse("sibling barrier handled")
	srv, store, _ := newAgentWakeFixture(t, provider)
	ctx := context.Background()
	done := session.AgentRun{ID: "watch-done", ParentSessionID: "wake-parent", AgentName: "developer", Prompt: "secret prompt", Status: "completed", StopReason: "completed", RunGeneration: 1, Output: "SECRET CHILD OUTPUT", OwnerInstanceID: "finished", UpdatedAt: time.Now()}
	running := session.AgentRun{ID: "watch-sibling", ParentSessionID: "wake-parent", AgentName: "developer", Status: "running", RunGeneration: 1, OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
	second := session.AgentRun{ID: "watch-second", ParentSessionID: done.ParentSessionID, RunGeneration: 2, Status: "completed", StopReason: "completed", NotifyWhenDone: true, NotifyOrigin: tools.QueueAgentOriginWeb, UpdatedAt: time.Now()}
	for _, row := range []session.AgentRun{done, second, running} {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now().UTC()
	watch := session.AgentWatch{
		ID: "watch-web", ParentSessionID: "wake-parent", Mode: session.AgentWatchModeAll,
		Note: "deploy watch note", State: session.AgentWatchStatePending, OwnerInstanceID: "host:1:1", CreatedAt: now, UpdatedAt: now,
		Targets: []session.AgentWatchTarget{{ChildSessionID: done.ID, RunGeneration: 1, Position: 0}, {ChildSessionID: second.ID, RunGeneration: 2, Position: 1}},
	}
	if err := store.CreateAgentWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	srv.wakeAgentParent("wake-parent")
	waitForServeCondition(t, 3*time.Second, func() bool {
		watches, err := store.ListAgentWatches(ctx, "wake-parent")
		return err == nil && len(watches) == 1 && watches[0].State == session.AgentWatchStateNotified
	}, "web watch acknowledgement")
	srv.agentWakeWG.Wait()
	requests := provider.RecordedRequests()
	if len(requests) != 1 {
		t.Fatalf("watch wake turns = %d, want 1", len(requests))
	}
	notice := coreMessageText(requests[0].Messages)
	if !strings.Contains(notice, "watch-web") || !strings.Contains(notice, "deploy watch note") || !strings.Contains(notice, "watch-done") || strings.Count(notice, `"agent_id":"watch-second"`) != 1 || strings.Contains(notice, running.ID) || strings.Contains(notice, "SECRET CHILD OUTPUT") || strings.Contains(notice, "All subagents") {
		t.Fatalf("web watch notice = %s", notice)
	}
	storedDone, _ := store.GetAgentRun(ctx, done.ID)
	storedRunning, _ := store.GetAgentRun(ctx, running.ID)
	storedSecond, _ := store.GetAgentRun(ctx, second.ID)
	if storedDone.NotifiedAt.IsZero() || storedSecond.NotifiedAt.IsZero() || storedRunning.NotifiedAt != (time.Time{}) || !storedRunning.CollectedAt.IsZero() {
		t.Fatalf("after watch wake done=%+v running=%+v", storedDone, storedRunning)
	}
	// The unrelated sibling later settles through the normal all-children barrier.
	running.Status, running.StopReason, running.UpdatedAt = "completed", "completed", time.Now()
	if err := store.PutAgentRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	srv.wakeAgentParent("wake-parent")
	waitForServeCondition(t, 3*time.Second, func() bool {
		row, err := store.GetAgentRun(ctx, running.ID)
		return err == nil && !row.NotifiedAt.IsZero()
	}, "later sibling barrier wake")
	srv.agentWakeWG.Wait()
	requests = provider.RecordedRequests()
	if len(requests) != 2 {
		t.Fatalf("barrier wake turns = %d, want 2", len(requests))
	}
	notice = core.MessageText(requests[1].Messages[len(requests[1].Messages)-1])
	if !strings.Contains(notice, "All subagents") || !strings.Contains(notice, running.ID) || strings.Contains(notice, "deploy watch note") {
		t.Fatalf("later barrier notice = %s", notice)
	}
}

func TestPendingWebAgentWakeCoalescesWatchAndEager(t *testing.T) {
	srv, store, _ := newAgentWakeFixture(t, mockprovider.NewMockProvider("debug"))
	_ = srv
	ctx := context.Background()
	done := session.AgentRun{ID: "coalesce-child", ParentSessionID: "wake-parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", NotifyWhenDone: true, NotifyOrigin: tools.QueueAgentOriginWeb, OwnerInstanceID: "finished", UpdatedAt: time.Now()}
	if err := store.PutAgentRun(ctx, done); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.CreateAgentWatch(ctx, session.AgentWatch{ID: "coalesce-watch", ParentSessionID: "wake-parent", Mode: session.AgentWatchModeAny, State: session.AgentWatchStatePending, CreatedAt: now, UpdatedAt: now, Targets: []session.AgentWatchTarget{{ChildSessionID: done.ID, RunGeneration: 1}}}); err != nil {
		t.Fatal(err)
	}
	wake, err := pendingWebAgentWakeResult(ctx, store, "wake-parent")
	if err != nil || !wake.Barrier || len(wake.Events) != 1 || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != "coalesce-watch" {
		t.Fatalf("web coalesced wake = %+v err=%v", wake, err)
	}
	events, barrier, err := pendingWebAgentWake(ctx, store, "wake-parent")
	if err != nil || !barrier || len(events) != 1 || events[0].ID != done.ID {
		t.Fatalf("compat wrapper = %+v barrier=%v err=%v", events, barrier, err)
	}
}

func coreMessageText(messages []core.Message) string {
	parts := make([]string, 0, len(messages))
	for _, msg := range messages {
		parts = append(parts, core.MessageText(msg))
	}
	return strings.Join(parts, "\n")
}
