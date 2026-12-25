package chat

import (
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
	"github.com/term-llm/term-llm/internal/tui/chat/agentbarrier"
)

func agentbarrierPendingWake(t *testing.T, store session.Store, parent string) ([]session.AgentRun, bool, error) {
	t.Helper()
	result, err := agentbarrier.PendingWakeState(t.Context(), store, parent)
	if err != nil {
		return nil, false, err
	}
	return result.Events, result.Barrier, nil
}

func TestAgentBarrierEagerNotifyWakesWhileSiblingRuns(t *testing.T) {
	m, store, manager, c := barrierFixture(t)
	eager := putBarrierChild(t, store, m.SessionID(), "eager", "completed")
	eager.NotifyWhenDone, eager.NotifyOrigin = true, tools.QueueAgentOriginTUI
	must.NoErr(t, store.PutAgentRun(t.Context(), eager))
	sibling := putBarrierChild(t, store, m.SessionID(), "sibling", "running")
	runner := &barrierTestRunner{requests: make(chan runpkg.Request, 2)}
	m.SetRunner(runner)
	visible := newTestChatModel(false)
	driveBarrierCommands(t, visible, c.checkCmd(manager))
	req := receiveBarrierRequest(t, runner)
	notice := core.MessageText(req.Messages[len(req.Messages)-1])
	if strings.Contains(notice, "All subagents") || !strings.Contains(notice, eager.ID) || strings.Contains(notice, "SECRET CHILD OUTPUT") {
		t.Fatalf("eager notice = %s", notice)
	}
	waitBarrierRun(t, manager, m.SessionID())
	got, err := store.GetAgentRun(t.Context(), eager.ID)
	if err != nil || got.NotifiedAt.IsZero() {
		t.Fatalf("eager completion not acknowledged: %+v %v", got, err)
	}
	got, err = store.GetAgentRun(t.Context(), sibling.ID)
	if err != nil || !got.NotifiedAt.IsZero() || !got.CollectedAt.IsZero() {
		t.Fatalf("running sibling consumed by eager wake: %+v %v", got, err)
	}
	sibling.Status, sibling.StopReason = "completed", "completed"
	must.NoErr(t, store.PutAgentRun(t.Context(), sibling))
	c.retryAt = time.Time{}
	driveBarrierCommands(t, visible, c.checkCmd(manager))
	req = receiveBarrierRequest(t, runner)
	notice = core.MessageText(req.Messages[len(req.Messages)-1])
	if !strings.Contains(notice, "All subagents") || !strings.Contains(notice, sibling.ID) {
		t.Fatalf("later barrier notice = %s", notice)
	}
	waitBarrierRun(t, manager, m.SessionID())
	got, err = store.GetAgentRun(t.Context(), sibling.ID)
	if err != nil || got.NotifiedAt.IsZero() {
		t.Fatalf("sibling completion not acknowledged: %+v %v", got, err)
	}
}

func TestAgentBarrierEagerRequiresAcceptedOriginAndDoesNotConsume(t *testing.T) {
	m, store, manager, c := barrierFixture(t)
	row := putBarrierChild(t, store, m.SessionID(), "ignored-eager", "completed")
	row.NotifyWhenDone, row.NotifyOrigin = true, tools.QueueAgentOriginTelegram
	must.NoErr(t, store.PutAgentRun(t.Context(), row))
	putBarrierChild(t, store, m.SessionID(), "running-sibling", "running")
	runner := &barrierTestRunner{requests: make(chan runpkg.Request, 1)}
	m.SetRunner(runner)
	driveBarrierCommands(t, newTestChatModel(false), c.checkCmd(manager))
	if manager.HasActive(m.SessionID()) {
		t.Fatal("unaccepted eager origin woke parent while sibling ran")
	}
	got, err := store.GetAgentRun(t.Context(), row.ID)
	if err != nil || !got.NotifiedAt.IsZero() || !got.CollectedAt.IsZero() {
		t.Fatalf("ignored eager event was consumed: %+v %v", got, err)
	}
}

func TestPendingWakePrefersBarrierOverEager(t *testing.T) {
	m, store, _, _ := barrierFixture(t)
	eager := putBarrierChild(t, store, m.SessionID(), "eager", "completed")
	eager.NotifyWhenDone, eager.NotifyOrigin = true, tools.QueueAgentOriginTUI
	must.NoErr(t, store.PutAgentRun(t.Context(), eager))
	other := putBarrierChild(t, store, m.SessionID(), "other", "running")
	events, barrier, err := agentbarrierPendingWake(t, store, m.SessionID())
	if err != nil || barrier || len(events) != 1 || events[0].ID != eager.ID {
		t.Fatalf("eager-only wake = %+v barrier=%v err=%v", events, barrier, err)
	}
	other.Status, other.StopReason = "completed", "completed"
	must.NoErr(t, store.PutAgentRun(t.Context(), other))
	events, barrier, err = agentbarrierPendingWake(t, store, m.SessionID())
	if err != nil || !barrier || len(events) != 2 {
		t.Fatalf("complete barrier = %+v barrier=%v err=%v", events, barrier, err)
	}
}
