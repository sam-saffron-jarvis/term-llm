package chat

import (
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tui/chat/agentbarrier"
)

func TestAgentBarrierWatchWakesTUIWithNoteAndPersistsNotice(t *testing.T) {
	m, store, manager, c := barrierFixture(t)
	parent := m.SessionID()
	done := putBarrierChild(t, store, parent, "watch-done", "completed")
	running := putBarrierChild(t, store, parent, "watch-running", "running")
	now := time.Now().UTC()
	watch := session.AgentWatch{
		ID: "watch-tui", ParentSessionID: parent, Mode: session.AgentWatchModeAny, Note: "check UI watch note",
		State: session.AgentWatchStatePending, CreatedAt: now, UpdatedAt: now,
		Targets: []session.AgentWatchTarget{{ChildSessionID: done.ID, RunGeneration: 1, Position: 0}, {ChildSessionID: running.ID, RunGeneration: 1, Position: 1}},
	}
	if err := store.CreateAgentWatch(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	runner := &barrierTestRunner{requests: make(chan runpkg.Request, 2)}
	m.SetRunner(runner)
	visible := newTestChatModel(false)
	driveBarrierCommands(t, visible, c.checkCmd(manager))
	req := receiveBarrierRequest(t, runner)
	notice := core.MessageText(req.Messages[len(req.Messages)-1])
	if strings.Contains(notice, "All subagents") || !strings.Contains(notice, "watch-tui") || !strings.Contains(notice, "check UI watch note") || !strings.Contains(notice, done.ID) || strings.Contains(notice, "SECRET CHILD OUTPUT") {
		t.Fatalf("TUI watch notice = %s", notice)
	}
	waitBarrierRun(t, manager, parent)
	watches, err := store.ListAgentWatches(t.Context(), parent)
	if err != nil || len(watches) != 1 || watches[0].State != session.AgentWatchStateNotified {
		t.Fatalf("TUI watch acknowledgement = %+v err=%v", watches, err)
	}
	storedDone, _ := store.GetAgentRun(t.Context(), done.ID)
	storedRunning, _ := store.GetAgentRun(t.Context(), running.ID)
	if storedDone.NotifiedAt.IsZero() || storedRunning.NotifiedAt != (time.Time{}) || !storedRunning.CollectedAt.IsZero() {
		t.Fatalf("after TUI watch wake done=%+v running=%+v", storedDone, storedRunning)
	}
	messages, err := store.GetMessages(t.Context(), parent, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	persisted := false
	for _, row := range messages {
		text := row.TextContent
		if text == "" {
			text = core.MessageText(row.ToLLMMessage())
		}
		if strings.Contains(text, "check UI watch note") && strings.Contains(text, "watch-tui") {
			persisted = true
			break
		}
	}
	if !persisted {
		t.Fatalf("watch notice with note did not persist in transcript: %+v", messages)
	}
	// Unrelated sibling later wakes through the barrier (and is acknowledged);
	// the satisfied watch is not offered again.
	storedRunning.Status, storedRunning.StopReason = "completed", "completed"
	if err := store.PutAgentRun(t.Context(), storedRunning); err != nil {
		t.Fatal(err)
	}
	c.retryAt = time.Time{}
	driveBarrierCommands(t, visible, c.checkCmd(manager))
	req = receiveBarrierRequest(t, runner)
	notice = core.MessageText(req.Messages[len(req.Messages)-1])
	if !strings.Contains(notice, "All subagents") || !strings.Contains(notice, running.ID) || strings.Contains(notice, "check UI watch note") {
		t.Fatalf("TUI later barrier notice = %s", notice)
	}
	waitBarrierRun(t, manager, parent)
	storedRunning, _ = store.GetAgentRun(t.Context(), running.ID)
	if storedRunning.NotifiedAt.IsZero() {
		t.Fatalf("later barrier did not acknowledge sibling: %+v", storedRunning)
	}
}

func TestAgentBarrierWatchCoalescesWithEagerAndBarrier(t *testing.T) {
	m, store, _, _ := barrierFixture(t)
	parent := m.SessionID()
	eager := putBarrierChild(t, store, parent, "coalesce-done", "completed")
	eager.NotifyWhenDone, eager.NotifyOrigin = true, tools.QueueAgentOriginTUI
	if err := store.PutAgentRun(t.Context(), eager); err != nil {
		t.Fatal(err)
	}
	sibling := putBarrierChild(t, store, parent, "coalesce-running", "running")
	now := time.Now().UTC()
	if err := store.CreateAgentWatch(t.Context(), session.AgentWatch{
		ID: "coalesce-tui-watch", ParentSessionID: parent, Mode: session.AgentWatchModeAny, Note: "coalesced",
		State: session.AgentWatchStatePending, CreatedAt: now, UpdatedAt: now,
		Targets: []session.AgentWatchTarget{{ChildSessionID: eager.ID, RunGeneration: 1, Position: 0}, {ChildSessionID: sibling.ID, RunGeneration: 1, Position: 1}},
	}); err != nil {
		t.Fatal(err)
	}
	wake, err := agentbarrier.PendingWakeState(t.Context(), store, parent)
	if err != nil || wake.Barrier || len(wake.Events) != 1 || wake.Events[0].ID != eager.ID || len(wake.Watches) != 1 || wake.Watches[0].Claim.WatchID != "coalesce-tui-watch" {
		t.Fatalf("TUI coalesced wake = %+v err=%v", wake, err)
	}
}
