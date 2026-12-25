package session

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAgentRunContinuationResetsCollectionAndWakeGeneration(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	first := AgentRun{ID: "child", ParentSessionID: "parent", AgentName: "developer", Prompt: "work", Status: "completed", OwnerInstanceID: "host:1:1", RunGeneration: 1, NotifyWhenDone: true, NotifyOrigin: "web", UpdatedAt: time.Now()}
	must.NoErr(t, store.PutAgentRun(ctx, first))
	if ok, err := store.MarkAgentRunNotified(ctx, first.ID, 1, time.Now()); err != nil || !ok {
		t.Fatalf("mark first generation: %t %v", ok, err)
	}
	must.NoErr(t, store.CollectAgentRun(ctx, first.ID, time.Now()))
	first.Status = "queued"
	first.RunGeneration = 2
	must.NoErr(t, store.PutAgentRun(ctx, first))
	got, err := store.GetAgentRun(ctx, first.ID)
	if err != nil || got.RunGeneration != 2 || !got.NotifiedAt.IsZero() || !got.CollectedAt.IsZero() {
		t.Fatalf("continuation stale delivery state: %+v %v", got, err)
	}
	if ok, err := store.MarkAgentRunNotified(ctx, first.ID, 1, time.Now()); err != nil || ok {
		t.Fatalf("stale generation acknowledged: %t %v", ok, err)
	}
	first.RunGeneration = 1
	first.Status = "completed"
	must.NoErr(t, store.PutAgentRun(ctx, first))
	first.RunGeneration = 2
	first.Status = "completed"
	must.NoErr(t, store.PutAgentRun(ctx, first))
	first.Status = "running"
	must.NoErr(t, store.PutAgentRun(ctx, first))
	got, err = store.GetAgentRun(ctx, first.ID)
	if err != nil || got.Status != "completed" || got.RunGeneration != 2 {
		t.Fatalf("stale persistence rewrote terminal run: %+v %v", got, err)
	}
}

func TestAsAgentRunStoreUnsupported(t *testing.T) {
	if got := AsAgentRunStore(NewLoggingStore(&NoopStore{}, nil)); got != nil {
		t.Fatalf("unsupported store gained persistence: %T", got)
	}
}

func TestAgentRunStoreReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	ctx := context.Background()
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	now := time.Now().UTC().Truncate(time.Millisecond)
	run := AgentRun{ID: "child", ParentSessionID: "parent", AgentName: "developer", Prompt: "work", Status: "running", OwnerInstanceID: "host:123:456", UpdatedAt: now, TurnsGranted: 20}
	must.NoErr(t, store.PutAgentRun(ctx, run))
	must.NoErr(t, store.Close())
	store, err = NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	defer store.Close()
	got, err := store.GetAgentRun(ctx, "child")
	if err != nil || got.Status != "running" || got.ParentSessionID != "parent" {
		t.Fatalf("GetAgentRun = %+v, %v", got, err)
	}
	run.Status = "turn_limit"
	must.NoErr(t, store.PutAgentRun(ctx, run))
	must.NoErr(t, store.CollectAgentRun(ctx, run.ID, now))
	if current, err := store.GetAgentRun(ctx, run.ID); err != nil || current.Status != "turn_limit" || current.CollectedAt.IsZero() {
		t.Fatalf("collect changed state: %+v, %v", current, err)
	}
	list, err := store.ListAgentRuns(ctx, "parent")
	if err != nil || len(list) != 1 || list[0].Status != "turn_limit" || list[0].CollectedAt.IsZero() {
		t.Fatalf("ListAgentRuns = %+v, %v", list, err)
	}
	other, err := store.ListAgentRuns(ctx, "other")
	if err != nil || len(other) != 0 {
		t.Fatalf("other parent = %+v, %v", other, err)
	}
}

func TestAgentCollectGenerationCannotConsumeContinuation(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	row := AgentRun{ID: "child", ParentSessionID: "parent", Status: "completed", OwnerInstanceID: "host", UpdatedAt: time.Now(), RunGeneration: 2}
	must.NoErr(t, store.PutAgentRun(ctx, row))
	must.NoErr(t, store.CollectAgentRunGeneration(ctx, row.ID, 1, time.Now()))
	got, err := store.GetAgentRun(ctx, row.ID)
	if err != nil || !got.CollectedAt.IsZero() {
		t.Fatalf("stale collection consumed new run: %+v %v", got, err)
	}
}

func TestAgentStopSuppressionPreservesEarlierCompletedTurns(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	for _, row := range []AgentRun{
		{ID: "earlier", ParentSessionID: "parent", ParentResponseID: "previous", Status: "completed", StopReason: "completed", NotifyOrigin: "web", NotifyWhenDone: true, OwnerInstanceID: "host", UpdatedAt: time.Now()},
		{ID: "racing", ParentSessionID: "parent", ParentResponseID: "stopped", Status: "completed", StopReason: "completed", NotifyOrigin: "web", NotifyWhenDone: true, OwnerInstanceID: "host", UpdatedAt: time.Now()},
		{ID: "running", ParentSessionID: "parent", ParentResponseID: "previous", Status: "running", NotifyOrigin: "web", NotifyWhenDone: true, OwnerInstanceID: "host", UpdatedAt: time.Now()},
	} {
		must.NoErr(t, store.PutAgentRun(ctx, row))
	}
	must.NoErr(t, store.SuppressAgentWakesForTurn(ctx, "parent", "stopped"))
	earlier, err := store.GetAgentRun(ctx, "earlier")
	if err != nil || earlier.WakeSuppressed || earlier.StopReason != "completed" {
		t.Fatalf("earlier completion clobbered: %+v %v", earlier, err)
	}
	for _, id := range []string{"racing", "running"} {
		row, err := store.GetAgentRun(ctx, id)
		if err != nil || !row.WakeSuppressed {
			t.Fatalf("stop did not suppress %s: %+v %v", id, row, err)
		}
	}
}

func TestAgentWakeDurableAdmissionRejectsInvalidatedEvent(t *testing.T) {
	for _, operation := range []string{"collect", "stop", "generation", "delete"} {
		t.Run(operation, func(t *testing.T) {
			store, err := NewSQLiteStore(Config{Enabled: true, Path: filepath.Join(t.TempDir(), "s.db")})
			must.NoErr(t, err)
			defer store.Close()
			ctx := context.Background()
			must.NoErr(t, store.Create(ctx, &Session{ID: "parent", Origin: OriginWeb, Status: StatusActive}))
			event := AgentRun{ID: "child", ParentSessionID: "parent", Status: "completed", NotifyOrigin: "web", NotifyWhenDone: true, RunGeneration: 1, OwnerInstanceID: "host", UpdatedAt: time.Now()}
			must.NoErr(t, store.PutAgentRun(ctx, event))
			switch operation {
			case "collect":
				err = store.CollectAgentRunGeneration(ctx, event.ID, 1, time.Now())
			case "stop":
				err = store.SuppressPendingAgentWakes(ctx, "parent")
			case "generation":
				next := event
				next.RunGeneration++
				err = store.PutAgentRun(ctx, next)
			case "delete":
				err = store.Delete(ctx, "parent")
			}
			must.NoErr(t, err)
			_, err = store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "wake", SessionID: "parent", OwnerInstanceID: "new-host", RunEpoch: 1, AgentEvents: []AgentRun{event}})
			if !errors.Is(err, ErrSessionTurnOwned) {
				t.Fatalf("%s admitted stale event: %v", operation, err)
			}
		})
	}
}
