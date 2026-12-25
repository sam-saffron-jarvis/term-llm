package session

import (
	"context"
	"testing"

	planpkg "github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSQLitePlanSnapshotLifecycle(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: t.TempDir() + "/sessions.db"})
	must.NoErr(t, err)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	planStore, ok := store.(PlanSnapshotStore)
	if !ok {
		t.Fatal("SQLite store does not implement PlanSnapshotStore")
	}
	if got, version, err := planStore.LoadPlanSnapshot(ctx, sess.ID); err != nil || version != 0 || len(got.Plan) != 0 {
		t.Fatalf("initial LoadPlanSnapshot = %#v version=%d err=%v", got, version, err)
	}
	first := planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Inspect", Status: planpkg.StatusInProgress}}}
	version, err := planStore.SavePlanSnapshot(ctx, sess.ID, first)
	if err != nil || version != 1 {
		t.Fatalf("first SavePlanSnapshot version=%d err=%v", version, err)
	}
	second := planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Inspect", Status: planpkg.StatusCompleted}, {Step: "Test", Status: planpkg.StatusPending}}}
	version, err = planStore.SavePlanSnapshot(ctx, sess.ID, second)
	if err != nil || version != 2 {
		t.Fatalf("second SavePlanSnapshot version=%d err=%v", version, err)
	}
	got, version, err := planStore.LoadPlanSnapshot(ctx, sess.ID)
	if err != nil || version != 2 || !got.Equal(second) {
		t.Fatalf("LoadPlanSnapshot = %#v version=%d err=%v", got, version, err)
	}
	must.NoErr(t, planStore.DeletePlanSnapshot(ctx, sess.ID))
	if _, version, err := planStore.LoadPlanSnapshot(ctx, sess.ID); err != nil || version != 0 {
		t.Fatalf("load after clear version=%d err=%v", version, err)
	}
}

func TestSQLitePlanSnapshotDiscardsInvalidStoredSnapshot(t *testing.T) {
	store := openTestStore(t, t.TempDir()+"/sessions.db")
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `
		INSERT INTO session_plans (session_id, snapshot, version)
		VALUES (?, ?, 3)
	`, sess.ID, `{"plan":[{"step":"broken","status":"unknown"}]}`)))

	snapshot, version, err := store.LoadPlanSnapshot(ctx, sess.ID)
	must.NoErr(t, err, "LoadPlanSnapshot should recover from invalid stored state")
	if version != 0 || len(snapshot.Plan) != 0 {
		t.Fatalf("LoadPlanSnapshot = %#v version=%d, want empty", snapshot, version)
	}
	var rows int
	must.NoErr(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_plans WHERE session_id = ?`, sess.ID).Scan(&rows))
	if rows != 0 {
		t.Fatalf("invalid plan row remains: %d", rows)
	}
}

func TestSQLiteConditionalPlanCleanupPreservesNewerSnapshot(t *testing.T) {
	store := openTestStore(t, t.TempDir()+"/sessions.db")
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	newer := planpkg.Snapshot{Plan: []planpkg.Step{{Step: "New valid plan", Status: planpkg.StatusInProgress}}}
	raw, err := newer.CanonicalJSON()
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `
		INSERT INTO session_plans (session_id, snapshot, version)
		VALUES (?, ?, 4)
	`, sess.ID, string(raw))))

	deleted, err := store.deletePlanSnapshotVersion(ctx, sess.ID, 3)
	must.NoErr(t, err)
	if deleted {
		t.Fatal("cleanup for stale version deleted a newer snapshot")
	}
	got, version, err := store.LoadPlanSnapshot(ctx, sess.ID)
	if err != nil || version != 4 || !got.Equal(newer) {
		t.Fatalf("newer snapshot = %#v version=%d err=%v", got, version, err)
	}
}

func TestSQLitePlanSnapshotCascadesWithSessionDelete(t *testing.T) {
	store, err := NewStore(Config{Enabled: true, Path: t.TempDir() + "/sessions.db"})
	must.NoErr(t, err)
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: NewID(), Provider: "mock", Model: "mock", Mode: ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	planStore := store.(PlanSnapshotStore)
	must.NoErr(t, must.ErrOf(planStore.SavePlanSnapshot(ctx, sess.ID, planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Work", Status: planpkg.StatusPending}}})))
	must.NoErr(t, store.Delete(ctx, sess.ID))
	if _, version, err := planStore.LoadPlanSnapshot(ctx, sess.ID); err != nil || version != 0 {
		t.Fatalf("cascaded load version=%d err=%v", version, err)
	}
}
