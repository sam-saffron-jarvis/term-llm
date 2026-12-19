package session

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
)

func handleSequence(values ...string) func() (string, error) {
	var mu sync.Mutex
	i := 0
	return func() (string, error) {
		mu.Lock()
		defer mu.Unlock()
		if i >= len(values) {
			return values[len(values)-1], nil
		}
		i++
		return values[i-1], nil
	}
}

func TestAgentHandleFormatAndRandomness(t *testing.T) {
	for _, valid := range []string{"ak7m4", "a0000", "azzzz"} {
		if !ValidAgentHandle(valid) {
			t.Fatalf("%q should be valid", valid)
		}
	}
	for _, invalid := range []string{"", "AK7M4", "ak7m", "ak7m44", " ak7m4", "ak7mi", "ak7ml", "ak7mo", "ak7mu", "bk7m4", "20261219-164233-1a2b"} {
		if ValidAgentHandle(invalid) {
			t.Fatalf("%q should be invalid", invalid)
		}
	}
	seen := map[string]bool{}
	for range 200 {
		h, err := NewAgentHandle()
		if err != nil || !ValidAgentHandle(h) {
			t.Fatalf("NewAgentHandle = %q, %v", h, err)
		}
		seen[h] = true
	}
	if len(seen) < 150 {
		t.Fatalf("handles are not random enough: %d distinct of 200", len(seen))
	}
}

func TestAgentHandleReservationLifecycle(t *testing.T) {
	ctx := context.Background()
	store := newWatchSessionStore(t, "parent")
	if err := store.Create(ctx, &Session{ID: "other", Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	run := watchFixtureRun("child-a", "parent", "queued")
	run.Label = "Review races"
	handle, err := store.CreateAgentRunWithHandle(ctx, run, handleSequence("ak7m4"))
	if err != nil || handle != "ak7m4" {
		t.Fatalf("create = %q, %v", handle, err)
	}
	got, err := store.GetAgentRun(ctx, "child-a")
	if err != nil || got.Handle != "ak7m4" || got.Label != "Review races" {
		t.Fatalf("get = %+v, %v", got, err)
	}
	// A forced collision in the same parent retries; distinct IDs for identical labels.
	dup := watchFixtureRun("child-b", "parent", "queued")
	dup.Label = "Review races"
	handle, err = store.CreateAgentRunWithHandle(ctx, dup, handleSequence("ak7m4", "ap9x2"))
	if err != nil || handle != "ap9x2" {
		t.Fatalf("collision retry = %q, %v", handle, err)
	}
	// Unrelated parents may issue the same spelling independently.
	foreign := watchFixtureRun("child-c", "other", "queued")
	if handle, err = store.CreateAgentRunWithHandle(ctx, foreign, handleSequence("ak7m4")); err != nil || handle != "ak7m4" {
		t.Fatalf("foreign parent = %q, %v", handle, err)
	}
	if child, err := store.ResolveAgentHandle(ctx, "parent", "ak7m4"); err != nil || child != "child-a" {
		t.Fatalf("resolve own = %q, %v", child, err)
	}
	if child, err := store.ResolveAgentHandle(ctx, "other", "ak7m4"); err != nil || child != "child-c" {
		t.Fatalf("resolve other = %q, %v", child, err)
	}
	if _, err := store.ResolveAgentHandle(ctx, "parent", "azzzz"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown handle err = %v", err)
	}
	// Exhaustion degrades to ID-only with the run committed.
	exhausted := watchFixtureRun("child-d", "parent", "queued")
	if handle, err = store.CreateAgentRunWithHandle(ctx, exhausted, handleSequence("ak7m4", "ap9x2")); err != nil || handle != "" {
		t.Fatalf("exhaustion = %q, %v", handle, err)
	}
	if got, err := store.GetAgentRun(ctx, "child-d"); err != nil || got.Handle != "" || got.ID != "child-d" {
		t.Fatalf("exhausted run = %+v, %v", got, err)
	}
	// A missing parent session row degrades to ID-only.
	orphan := watchFixtureRun("child-e", "missing-parent", "queued")
	if handle, err = store.CreateAgentRunWithHandle(ctx, orphan, handleSequence("ak7m4")); err != nil || handle != "" {
		t.Fatalf("orphan = %q, %v", handle, err)
	}
	// An invalid candidate is an error that leaves neither the run nor a handle.
	bad := watchFixtureRun("child-f", "parent", "queued")
	if _, err = store.CreateAgentRunWithHandle(ctx, bad, handleSequence("AK7M4")); err == nil {
		t.Fatal("invalid candidate accepted")
	}
	if _, err := store.GetAgentRun(ctx, "child-f"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("failed reservation leaked run: %v", err)
	}
	// Upserts, later generations, collection and child deletion never rebind.
	got.Status, got.RunGeneration, got.Handle = "completed", 2, "azzzz"
	if err := store.PutAgentRun(ctx, got); err != nil {
		t.Fatal(err)
	}
	if err := store.CollectAgentRun(ctx, "child-a", time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `DELETE FROM session_agent_runs WHERE child_session_id='child-a'`); err != nil {
		t.Fatal(err)
	}
	if child, err := store.ResolveAgentHandle(ctx, "parent", "ak7m4"); err != nil || child != "child-a" {
		t.Fatalf("handle released after deletion: %q, %v", child, err)
	}
	reuse := watchFixtureRun("child-g", "parent", "queued")
	if handle, _ := store.CreateAgentRunWithHandle(ctx, reuse, handleSequence("ak7m4", "ak7m5")); handle != "ak7m5" {
		t.Fatalf("deleted child's handle was reused: %q", handle)
	}
	list, err := store.ListAgentRuns(ctx, "parent")
	if err != nil {
		t.Fatal(err)
	}
	handles := map[string]string{}
	for _, r := range list {
		handles[r.ID] = r.Handle
	}
	if handles["child-b"] != "ap9x2" || handles["child-g"] != "ak7m5" || handles["child-d"] != "" {
		t.Fatalf("list handles = %v", handles)
	}
}

func TestAgentHandleConcurrentManagersRetryOnlyCollisions(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	first, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if err := first.Create(ctx, &Session{ID: "parent", Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	second, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	candidates := []string{"a0001", "a0002", "a0003", "a0004", "a0005"}
	var wg sync.WaitGroup
	results := make([]string, 4)
	errs := make([]error, 4)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			store := first
			if i%2 == 1 {
				store = second
			}
			run := watchFixtureRun("child-"+string(rune('a'+i)), "parent", "queued")
			results[i], errs[i] = store.CreateAgentRunWithHandle(ctx, run, handleSequence(candidates...))
		}(i)
	}
	wg.Wait()
	seen := map[string]bool{}
	for i, h := range results {
		if errs[i] != nil && !strings.Contains(errs[i].Error(), "locked") && !strings.Contains(errs[i].Error(), "busy") {
			t.Fatalf("worker %d: %v", i, errs[i])
		}
		if h == "" {
			continue
		}
		if seen[h] {
			t.Fatalf("handle %q issued twice: %v", h, results)
		}
		seen[h] = true
	}
	var bound int
	if err := first.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_agent_handles WHERE parent_session_id='parent'`).Scan(&bound); err != nil || bound != len(seen) {
		t.Fatalf("bound = %d, want %d: %v", bound, len(seen), err)
	}
}

func TestAgentHandleBranchExclusions(t *testing.T) {
	ctx := context.Background()
	store, source := newBranchTestStore(t)
	if handle, err := store.CreateAgentRunWithHandle(ctx, watchFixtureRun("child-a", source.ID, "completed"), handleSequence("ak7m4")); err != nil || handle != "ak7m4" {
		t.Fatalf("seed = %q, %v", handle, err)
	}
	branch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{IdempotencyKey: "fork-1"})
	if err != nil {
		t.Fatal(err)
	}
	child := branch.Session.ID
	// The inherited spelling is excluded but never addressable in the branch.
	if _, err := store.ResolveAgentHandle(ctx, child, "ak7m4"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("inherited handle resolved: %v", err)
	}
	if handle, err := store.CreateAgentRunWithHandle(ctx, watchFixtureRun("child-b", child, "queued"), handleSequence("ak7m4", "ap9x2")); err != nil || handle != "ap9x2" {
		t.Fatalf("branch collision = %q, %v", handle, err)
	}
	// Repeat branch creation is idempotent; nested forks inherit both spellings.
	again, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{IdempotencyKey: "fork-1"})
	if err != nil || again.Session.ID != child || !again.Reused {
		t.Fatalf("replay = %+v, %v", again, err)
	}
	nested, err := store.CreateBranch(ctx, child, CreateBranchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if handle, err := store.CreateAgentRunWithHandle(ctx, watchFixtureRun("child-c", nested.Session.ID, "queued"), handleSequence("ak7m4", "ap9x2", "a0000")); err != nil || handle != "a0000" {
		t.Fatalf("nested branch = %q, %v", handle, err)
	}
	// Deleting the source does not release the branch's exclusions.
	if err := store.Delete(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	if handle, _ := store.CreateAgentRunWithHandle(ctx, watchFixtureRun("child-d", child, "queued"), handleSequence("ak7m4", "a1111")); handle != "a1111" {
		t.Fatalf("source deletion released exclusion: %q", handle)
	}
	// The source namespace is unaffected by the branch's own bindings.
	if handle, _ := store.CreateAgentRunWithHandle(ctx, watchFixtureRun("child-e", nested.Session.ID, "queued"), handleSequence("ap9x2", "a2222")); handle != "a2222" {
		t.Fatalf("nested branch reused inherited spelling: %q", handle)
	}
}

func TestAgentRunLabelSurvivesStaleSnapshots(t *testing.T) {
	ctx := context.Background()
	store := newWatchSessionStore(t, "parent")
	run := watchFixtureRun("child", "parent", "running")
	run.Label = "Old"
	if err := store.PutAgentRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := store.SetAgentRunLabel(ctx, "child", 1, "New"); err != nil {
		t.Fatal(err)
	}
	stale := run
	stale.TurnsUsed = 3
	if err := store.PutAgentRun(ctx, stale); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetAgentRun(ctx, "child"); got.Label != "New" || got.TurnsUsed != 3 {
		t.Fatalf("stale snapshot reverted label: %+v", got)
	}
	if err := store.SetAgentRunLabel(ctx, "child", 0, "Wrong generation"); err != nil {
		t.Fatal(err)
	}
	next := run
	next.RunGeneration, next.Label = 2, "Next"
	if err := store.PutAgentRun(ctx, next); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetAgentRun(ctx, "child"); got.Label != "Next" {
		t.Fatalf("new generation label = %q", got.Label)
	}
}

func TestAgentHandleMigrationV81(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Create(ctx, &Session{ID: "parent", Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	fresh, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil {
		t.Fatal(err)
	}
	// Synthetic v80 fixture: v81 only adds the reservation table.
	if _, err := store.db.Exec(`DROP TABLE session_agent_handles;
		UPDATE schema_version SET version = 80;
		CREATE TRIGGER fail_v81 BEFORE UPDATE OF version ON schema_version WHEN NEW.version = 81
		BEGIN SELECT RAISE(ABORT, 'injected v81 marker failure'); END`); err != nil {
		t.Fatal(err)
	}
	legacy := watchFixtureRun("legacy", "parent", "completed")
	if err := store.PutAgentRun(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	ro, err := NewSQLiteStore(Config{Path: path, ReadOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := ro.GetAgentRun(ctx, "legacy"); err != nil || got.Handle != "" {
		t.Fatalf("read-only v80 run = %+v, %v", got, err)
	}
	if _, err := ro.CreateAgentRunWithHandle(ctx, legacy, handleSequence("ak7m4")); !errors.Is(err, ErrAgentHandlesUnsupported) {
		t.Fatalf("read-only mint err = %v", err)
	}
	_ = ro.Close()
	if err := initSchema(store.db); err == nil || !strings.Contains(err.Error(), "injected v81 marker failure") {
		t.Fatalf("migration error = %v", err)
	}
	if exists, err := sqliteutil.TableExists(store.db, "session_agent_handles"); err != nil || exists {
		t.Fatalf("rollback left table = %v: %v", exists, err)
	}
	if _, err := store.db.Exec(`DROP TRIGGER fail_v81`); err != nil {
		t.Fatal(err)
	}
	if err := initSchema(store.db); err != nil {
		t.Fatal(err)
	}
	upgraded, err := sqliteutil.SchemaSignature(ctx, store.db)
	if err != nil || !reflect.DeepEqual(fresh, upgraded) {
		t.Fatalf("fresh and upgraded schema differ: %v", err)
	}
	// No backfill: legacy runs stay ID-only.
	if got, err := store.GetAgentRun(ctx, "legacy"); err != nil || got.Handle != "" || got.Status != "completed" {
		t.Fatalf("legacy run after migration = %+v, %v", got, err)
	}
}
