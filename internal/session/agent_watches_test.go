package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newWatchSessionStore(t *testing.T, parent string) *SQLiteStore {
	t.Helper()
	store, err := NewSQLiteStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	ctx := context.Background()
	if err := store.Create(ctx, &Session{ID: parent, Provider: "test", Model: "test", Origin: OriginWeb, Status: StatusActive, CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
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
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Millisecond)
	watch := AgentWatch{
		ID: "watch-1", ParentSessionID: "parent", ParentResponseID: "resp-1", Mode: AgentWatchModeAny,
		FailFast: true, Note: "  preserve note  ", OwnerInstanceID: "host:1:1", CreatedAt: now, UpdatedAt: now,
		Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 3, Position: 0}, {ChildSessionID: "child-b", RunGeneration: 1, Position: 1}},
	}
	if err := store.CreateAgentWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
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
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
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
	if err := store.CreateAgentWatch(ctx, AgentWatch{ID: "defaults", ParentSessionID: "parent", Targets: []AgentWatchTarget{{ChildSessionID: "child-c"}}}); err != nil {
		t.Fatal(err)
	}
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
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	watch := AgentWatch{ID: "watch-any", ParentSessionID: "parent", Mode: AgentWatchModeAny, Note: "keep", Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 1}, {ChildSessionID: "child-b", RunGeneration: 1}}}
	if err := store.CreateAgentWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	claim := []AgentWatchClaim{{WatchID: watch.ID}}
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp-fail", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 1, AgentEvents: []AgentRun{rowA}, AgentWatches: claim})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM notification_awaited_agents`).Scan(new(int)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp-fail", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunFailed, EndedAt: time.Now().UTC(), AgentWatches: claim}); err != nil {
		t.Fatal(err)
	}
	watches, _ := store.ListAgentWatches(ctx, "parent")
	gotA, _ := store.GetAgentRun(ctx, rowA.ID)
	if len(watches) != 1 || watches[0].State != AgentWatchStatePending || !gotA.NotifiedAt.IsZero() {
		t.Fatalf("failed settlement acknowledged: watch=%+v event=%+v", watches, gotA)
	}
	// Provider failure leaves the durable wake pending for retry.
	lease, err = store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp-ok", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 2, AgentEvents: []AgentRun{rowA}, AgentWatches: claim})
	if err != nil {
		t.Fatalf("retry admission after failed provider turn: %v", err)
	}
	if _, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp-ok", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, EndedAt: time.Now().UTC(), AgentWatches: claim}); err != nil {
		t.Fatal(err)
	}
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
				if err := store.PutAgentRun(ctx, row); err != nil {
					t.Fatal(err)
				}
			}
			watch := AgentWatch{ID: "watch", ParentSessionID: "parent", Mode: AgentWatchModeAny, Targets: []AgentWatchTarget{{ChildSessionID: "child-a", RunGeneration: 1}, {ChildSessionID: "child-b", RunGeneration: 1}}}
			if err := store.CreateAgentWatch(ctx, watch); err != nil {
				t.Fatal(err)
			}
			events := []AgentRun{done}
			switch operation {
			case "collect":
				if err := store.CollectAgentRunGeneration(ctx, done.ID, 1, time.Now()); err != nil {
					t.Fatal(err)
				}
			case "suppress-event":
				if err := store.SuppressAgentEvents(ctx, events); err != nil {
					t.Fatal(err)
				}
			case "suppress-watch":
				if err := store.SuppressAgentWatches(ctx, "parent"); err != nil {
					t.Fatal(err)
				}
			case "retire-watch":
				if ok, err := store.RetireAgentWatch(ctx, watch.ID, "parent"); err != nil || !ok {
					t.Fatalf("retire = %v %v", ok, err)
				}
			case "generation":
				next := done
				next.RunGeneration = 2
				next.Status = "running"
				next.StopReason = ""
				if err := store.PutAgentRun(ctx, next); err != nil {
					t.Fatal(err)
				}
			case "archive":
				if err := store.Update(ctx, &Session{ID: "parent", Archived: true, UpdatedAt: time.Now()}); err != nil {
					t.Fatal(err)
				}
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
	if err := store.PutAgentRun(ctx, done); err != nil {
		t.Fatal(err)
	}
	watch := AgentWatch{ID: "watch", ParentSessionID: "parent", Mode: AgentWatchModeAny, Targets: []AgentWatchTarget{{ChildSessionID: "child", RunGeneration: 1}}}
	if err := store.CreateAgentWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "wake", SessionID: "parent", OwnerInstanceID: "owner", RunEpoch: 1, AgentEvents: []AgentRun{done}, AgentWatches: []AgentWatchClaim{{WatchID: watch.ID}}})
	if err != nil {
		t.Fatal(err)
	}
	next := done
	next.RunGeneration = 2
	next.Status = "running"
	next.StopReason = ""
	if err := store.PutAgentRun(ctx, next); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "wake", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, EndedAt: time.Now().UTC(), AgentWatches: []AgentWatchClaim{{WatchID: watch.ID}}}); err != nil {
		t.Fatal(err)
	}
	watches, err := store.ListAgentWatches(ctx, "parent")
	if err != nil || len(watches) != 1 || watches[0].State != AgentWatchStatePending {
		t.Fatalf("superseded watch acknowledged: %+v %v", watches, err)
	}
}

func TestAgentWatchSuppressionScopesAndRecurses(t *testing.T) {
	store := newWatchSessionStore(t, "parent")
	ctx := context.Background()
	now := time.Now().UTC()
	if err := store.PutAgentRun(ctx, AgentRun{ID: "child", ParentSessionID: "parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote:1:1", UpdatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, watch := range []AgentWatch{
		{ID: "parent-stop", ParentSessionID: "parent", ParentResponseID: "resp-stop", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "child"}}},
		{ID: "parent-other", ParentSessionID: "parent", ParentResponseID: "resp-other", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "earlier-child"}}},
		{ID: "parent-running", ParentSessionID: "parent", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "child"}}},
		{ID: "child-stop", ParentSessionID: "child", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "grandchild"}}},
		{ID: "other-session", ParentSessionID: "elsewhere", Mode: AgentWatchModeAll, CreatedAt: now, UpdatedAt: now, Targets: []AgentWatchTarget{{ChildSessionID: "other-child"}}},
	} {
		if err := store.CreateAgentWatch(ctx, watch); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.SuppressAgentWakesForTurn(ctx, "parent", "resp-stop"); err != nil {
		t.Fatal(err)
	}
	state := map[string]bool{}
	for _, parent := range []string{"parent", "child", "elsewhere"} {
		watches, err := store.ListAgentWatches(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		for _, watch := range watches {
			state[watch.ID] = watch.WakeSuppressed
		}
	}
	if !state["parent-stop"] || !state["parent-running"] || state["parent-other"] || state["child-stop"] || state["other-session"] {
		t.Fatalf("turn suppression state = %+v", state)
	}
	if err := store.SuppressPendingAgentWakes(ctx, "parent"); err != nil {
		t.Fatal(err)
	}
	state = map[string]bool{}
	for _, parent := range []string{"parent", "child", "elsewhere"} {
		watches, err := store.ListAgentWatches(ctx, parent)
		if err != nil {
			t.Fatal(err)
		}
		for _, watch := range watches {
			state[watch.ID] = watch.WakeSuppressed
		}
	}
	if !state["parent-stop"] || !state["parent-running"] || !state["parent-other"] || !state["child-stop"] || state["other-session"] {
		t.Fatalf("recursive stop suppression state = %+v", state)
	}
}
