package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newWatchSessionStore(t *testing.T, parent string) *SQLiteStore {
	t.Helper()
	store := newTestStore(t)
	ctx := context.Background()
	must.NoErr(t, store.Create(ctx, &Session{ID: parent, Provider: "test", Model: "test", Origin: OriginWeb, Status: StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	return store
}

func watchFixtureRun(id, parent, status string) AgentRun {
	reason := ""
	if status == "completed" {
		reason = "completed"
	}
	return AgentRun{ID: id, ParentSessionID: parent, AgentName: "developer", RunGeneration: 1, Status: status, StopReason: reason, OwnerInstanceID: "remote:1:1", UpdatedAt: time.Now()}
}

func TestAgentWatchStoreDurableRoundTripAndValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	watch := AgentWatch{
		ID: "watch-1", ParentSessionID: "parent", ParentResponseID: "resp-1", Mode: AgentWatchModeAny,
		FailFast: true, Note: "  preserve note  ", OwnerInstanceID: "host:1:1", CreatedAt: now, UpdatedAt: now,
		Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 3, Position: 0}, {ChildSessionID: "child-b", RunGeneration: 1, Position: 1}},
	}
	must.NoErr(t, store.CreateAgentWatch(ctx, watch))
	var awaited int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_awaited_agents`).Scan(&awaited); err != nil || awaited != 0 {
		t.Fatalf("watch wrote notification_awaited_agents: %d %v", awaited, err)
	}
	for _, invalid := range []AgentWatch{
		{ID: "", ParentSessionID: "parent", Targets: watch.Targets},
		{ID: "bad-mode", ParentSessionID: "parent", Mode: "first", Targets: watch.Targets},
		{ID: "bad-state", ParentSessionID: "parent", Mode: AgentWatchModeAll, State: AgentWatchStateNotified, Targets: watch.Targets},
		{ID: "no-targets", ParentSessionID: "parent", Mode: AgentWatchModeAll},
		{ID: "dup-target", ParentSessionID: "parent", Mode: AgentWatchModeAll, Targets: []AgentWatchTarget{{ChildSessionID: "x"}, {ChildSessionID: "x"}}},
	} {
		if err := store.CreateAgentWatch(ctx, invalid); err == nil {
			t.Fatalf("invalid watch %s accepted", invalid.ID)
		}
	}
	must.NoErr(t, store.Close())
	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	defer store.Close()
	listed, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(listed) != 1 {
		t.Fatalf("reloaded watches = %+v err=%v", listed, err)
	}
	got := listed[0]
	if got.ID != watch.ID || got.Mode != watch.Mode || !got.FailFast || got.Note != watch.Note || got.ParentResponseID != watch.ParentResponseID || got.State != AgentWatchStatePending || len(got.Targets) != 2 || got.Targets[0].ChildSessionID != "child-a" || got.Targets[0].RunGeneration != 3 || got.Targets[1].Position != 1 {
		t.Fatalf("reloaded watch = %+v", got)
	}
	// The default state/mode and timestamps are normalized on creation.
	must.NoErr(t, store.CreateAgentWatch(ctx, AgentWatch{ID: "defaults", ParentSessionID: "parent", Targets: []AgentWatchTarget{{ChildSessionID: "child-c"}}}))
	listed, err = store.ListAgentWatches(ctx, "parent")
	if err != nil || len(listed) != 2 {
		t.Fatalf("default watch = %+v err=%v", listed, err)
	}
}

func TestAgentWatchAdmissionAcknowledgesOnlyOnCompletedSettlement(t *testing.T) {
	store := newWatchSessionStore(t, "parent")
	ctx := context.Background()
	rowA := watchFixtureRun("child-a", "parent", "completed")
	rowB := watchFixtureRun("child-b", "parent", "running")
	for _, row := range []AgentRun{rowA, rowB} {
		must.NoErr(t, store.PutAgentRun(ctx, row))
	}
	watch := AgentWatch{ID: "watch-any", ParentSessionID: "parent", Mode: AgentWatchModeAny, Note: "keep", Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 1}, {ChildSessionID: "child-b", RunGeneration: 1}}}
	must.NoErr(t, store.CreateAgentWatch(ctx, watch))
	claim := []AgentWatchClaim{{WatchID: watch.ID}}
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp-fail", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 1, AgentEvents: []AgentRun{rowA}, AgentWatches: claim})
	must.NoErr(t, err)
	must.NoErr(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_awaited_agents`).Scan(new(int)))
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp-fail", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunFailed, EndedAt: time.Now().UTC(), AgentWatches: claim})))
	watches, _ := store.ListAgentWatches(ctx, "parent")
	gotA, _ := store.GetAgentRun(ctx, rowA.ID)
	if len(watches) != 1 || watches[0].State != AgentWatchStatePending || !gotA.NotifiedAt.IsZero() {
		t.Fatalf("failed settlement acknowledged: watch=%+v event=%+v", watches, gotA)
	}
	// Provider failure leaves the durable wake pending for retry.
	lease, err = store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp-ok", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 2, AgentEvents: []AgentRun{rowA}, AgentWatches: claim})
	must.NoErr(t, err, "retry admission after failed provider turn")
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp-ok", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, EndedAt: time.Now().UTC(), AgentWatches: claim})))
	watches, _ = store.ListAgentWatches(ctx, "parent")
	gotA, _ = store.GetAgentRun(ctx, rowA.ID)
	if len(watches) != 1 || watches[0].State != AgentWatchStateNotified || watches[0].NotifiedAt.IsZero() || gotA.NotifiedAt.IsZero() {
		t.Fatalf("completed settlement did not acknowledge: watch=%+v event=%+v", watches, gotA)
	}
	var awaited int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_awaited_agents`).Scan(&awaited); err != nil || awaited != 0 {
		t.Fatalf("watch admission created notification_awaited_agents: %d %v", awaited, err)
	}
}

func TestAgentWatchAdmissionRejectsInvalidatedWake(t *testing.T) {
	operations := []string{"collect", "suppress-event", "suppress-watch", "retire-watch", "generation", "archive", "missing-event"}
	for _, operation := range operations {
		t.Run(operation, func(t *testing.T) {
			store := newWatchSessionStore(t, "parent")
			ctx := context.Background()
			done := watchFixtureRun("child-a", "parent", "completed")
			running := watchFixtureRun("child-b", "parent", "running")
			for _, row := range []AgentRun{done, running} {
				must.NoErr(t, store.PutAgentRun(ctx, row))
			}
			watch := AgentWatch{ID: "watch", ParentSessionID: "parent", Mode: AgentWatchModeAny, Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 1}, {ChildSessionID: "child-b", RunGeneration: 1}}}
			must.NoErr(t, store.CreateAgentWatch(ctx, watch))
			events := []AgentRun{done}
			switch operation {
			case "collect":
				must.NoErr(t, store.CollectAgentRunGeneration(ctx, done.ID, 1, time.Now()))
			case "suppress-event":
				must.NoErr(t, store.SuppressAgentEvents(ctx, events))
			case "suppress-watch":
				must.NoErr(t, store.SuppressAgentWatches(ctx, "parent"))
			case "retire-watch":
				if ok, err := store.RetireAgentWatch(ctx, watch.ID, "parent"); err != nil || !ok {
					t.Fatalf("retire = %v %v", ok, err)
				}
			case "generation":
				next := done
				next.RunGeneration = 2
				next.Status = "running"
				next.StopReason = ""
				must.NoErr(t, store.PutAgentRun(ctx, next))
			case "archive":
				must.NoErr(t, store.Update(ctx, &Session{ID: "parent", Archived: true, UpdatedAt: time.Now()}))
			case "missing-event":
				events = nil
			}
			_, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "wake", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 1, AgentEvents: events, AgentWatches: []AgentWatchClaim{{WatchID: watch.ID}}})
			if !errors.Is(err, ErrSessionTurnOwned) {
				t.Fatalf("%s admitted invalidated watch: %v", operation, err)
			}
		})
	}
}

func TestAgentWatchAcknowledgementSkipsSupersededGeneration(t *testing.T) {
	store := newWatchSessionStore(t, "parent")
	ctx := context.Background()
	done := watchFixtureRun("child", "parent", "completed")
	must.NoErr(t, store.PutAgentRun(ctx, done))
	watch := AgentWatch{ID: "watch", ParentSessionID: "parent", Mode: AgentWatchModeAny, Targets: []AgentWatchTarget{{ChildSessionID: "child", RunGeneration: 1}}}
	must.NoErr(t, store.CreateAgentWatch(ctx, watch))
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "wake", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 1, AgentEvents: []AgentRun{done}, AgentWatches: []AgentWatchClaim{{WatchID: watch.ID}}})
	must.NoErr(t, err)
	next := done
	next.RunGeneration = 2
	next.Status = "running"
	next.StopReason = ""
	must.NoErr(t, store.PutAgentRun(ctx, next))
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "wake", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, EndedAt: time.Now().UTC(), AgentWatches: []AgentWatchClaim{{WatchID: watch.ID}}})))
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 || watches[0].State != AgentWatchStatePending {
		t.Fatalf("superseded watch acknowledged: %+v %v", watches, err)
	}
}

func TestAgentWatchSuppressionScopesAndRecurses(t *testing.T) {
	store := newWatchSessionStore(t, "parent")
	ctx := context.Background()
	now := time.Now().UTC()
	must.NoErr(t, store.PutAgentRun(ctx, AgentRun{ID: "child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: now}))
	for _, watch := range []AgentWatch{
		{ID: "parent-stop", ParentSessionID: "parent", ParentResponseID: "resp-stop", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "child"}}},
		{ID: "parent-other", ParentSessionID: "parent", ParentResponseID: "resp-other", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "earlier-child"}}},
		{ID: "parent-running", ParentSessionID: "parent", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "child"}}},
		{ID: "child-stop", ParentSessionID: "child", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "grandchild"}}},
		{ID: "other-session", ParentSessionID: "elsewhere", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "other-child"}}},
	} {
		must.NoErr(t, store.CreateAgentWatch(ctx, watch))
	}
	must.NoErr(t, store.SuppressAgentWakesForTurn(ctx, "parent", "resp-stop"))
	state := map[string]bool{}
	for _, parent := range []string{"parent", "child", "elsewhere"} {
		watches, err := store.ListAgentWatches(ctx, parent)
		must.NoErr(t, err)
		for _, watch := range watches {
			state[watch.ID] = watch.WakeSuppressed
		}
	}
	if !state["parent-stop"] || !state["parent-running"] || state["parent-other"] || state["child-stop"] || state["other-session"] {
		t.Fatalf("turn suppression state = %+v", state)
	}
	must.NoErr(t, store.SuppressPendingAgentWakes(ctx, "parent"))
	state = map[string]bool{}
	for _, parent := range []string{"parent", "child", "elsewhere"} {
		watches, err := store.ListAgentWatches(ctx, parent)
		must.NoErr(t, err)
		for _, watch := range watches {
			state[watch.ID] = watch.WakeSuppressed
		}
	}
	if !state["parent-stop"] || !state["parent-running"] || !state["parent-other"] || !state["child-stop"] || state["other-session"] {
		t.Fatalf("recursive stop suppression state = %+v", state)
	}
}
