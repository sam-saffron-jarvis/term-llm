package session

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/session/spilldb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSpillCounterAtomicForkAndResume(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStore(t, dbPath)
	parent := &Session{ID: "parent-spill", Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(ctx, parent))

	// First reservation starts at 1.
	n1, err := store.ReserveSpillNumber(ctx, parent.ID)
	must.NoErr(t, err)
	if n1 != 1 {
		t.Fatalf("first spill number = %d, want 1", n1)
	}

	// Fork inherits parent's highest reserved number (1), so fork's first spill is 2.
	branch, err := store.CreateBranch(ctx, parent.ID, CreateBranchOptions{IdempotencyKey: "fork-1"})
	must.NoErr(t, err)
	forkID := branch.Session.ID

	forkN, err := store.ReserveSpillNumber(ctx, forkID)
	must.NoErr(t, err)
	if forkN != 2 {
		t.Fatalf("fork first spill number = %d, want 2", forkN)
	}

	// Parent continues independently at 2.
	parentN2, err := store.ReserveSpillNumber(ctx, parent.ID)
	must.NoErr(t, err)
	if parentN2 != 2 {
		t.Fatalf("parent second spill number = %d, want 2", parentN2)
	}

	// Idempotent branch replay returns original fork without altering its counter.
	replay, err := store.CreateBranch(ctx, parent.ID, CreateBranchOptions{IdempotencyKey: "fork-1"})
	must.NoErr(t, err)
	if !replay.Reused || replay.Session.ID != forkID {
		t.Fatalf("branch replay = %+v", replay)
	}

	// Nested fork from forkID (last_reserved=2) starts at 3.
	nested, err := store.CreateBranch(ctx, forkID, CreateBranchOptions{})
	must.NoErr(t, err)
	nestedN, err := store.ReserveSpillNumber(ctx, nested.Session.ID)
	must.NoErr(t, err)
	if nestedN != 3 {
		t.Fatalf("nested fork first spill number = %d, want 3", nestedN)
	}

	// Deleting parent does not disturb fork's counter; missing parent returns ErrNotFound.
	must.NoErr(t, store.Delete(ctx, parent.ID))
	if _, err := SpillNumberReserver(NewLoggingStore(store, nil))(ctx, parent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted parent reserve err = %v, want ErrNotFound", err)
	}
	forkN3, err := store.ReserveSpillNumber(ctx, forkID)
	must.NoErr(t, err)
	if forkN3 != 3 {
		t.Fatalf("fork next spill after parent delete = %d, want 3", forkN3)
	}

	// Reopening store (resume) preserves durable counter.
	must.NoErr(t, store.Close())
	reopened := openTestStore(t, dbPath)
	forkN4, err := reopened.ReserveSpillNumber(ctx, forkID)
	must.NoErr(t, err)
	if forkN4 != 4 {
		t.Fatalf("resumed fork spill = %d, want 4", forkN4)
	}
}

func TestSpillCounterConcurrentMultiStoreDistinctNumbers(t *testing.T) {
	ctx := t.Context()
	dbPath := filepath.Join(t.TempDir(), "concurrent.db")
	s1 := openTestStore(t, dbPath)
	s2 := openTestStore(t, dbPath)

	sess := &Session{ID: "concurrent-sess", Provider: "mock", Model: "mock"}
	must.NoErr(t, s1.Create(ctx, sess))

	const total = 24
	results := make(chan int64, total)
	errs := make(chan error, total)
	var wg sync.WaitGroup
	for i := range total {
		wg.Add(1)
		st := s1
		if i%2 == 1 {
			st = s2
		}
		go func(store *SQLiteStore) {
			defer wg.Done()
			n, err := store.ReserveSpillNumber(ctx, sess.ID)
			if err != nil {
				errs <- err
				return
			}
			results <- n
		}(st)
	}
	wg.Wait()
	close(results)
	close(errs)

	for err := range errs {
		t.Fatalf("concurrent ReserveSpillNumber error: %v", err)
	}
	seen := make(map[int64]bool)
	for n := range results {
		if n <= 0 || seen[n] {
			t.Fatalf("invalid or duplicate spill number: %d", n)
		}
		seen[n] = true
	}
	if len(seen) != total {
		t.Fatalf("got %d distinct numbers, want %d", len(seen), total)
	}
}

func TestSpillCounterUnsupportedStoresAndDeleteCleansScratchDir(t *testing.T) {
	ctx := t.Context()
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	if _, ok := ScratchStoreIdentity(&NoopStore{}); ok {
		t.Fatal("NoopStore reported scratch identity")
	}
	if SpillNumberReserver(&NoopStore{}) != nil {
		t.Fatal("NoopStore exposed SpillNumberReserver")
	}

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStore(t, dbPath)
	ro, err := NewSQLiteStore(Config{Enabled: true, Path: dbPath, ReadOnly: true})
	must.NoErr(t, err)
	t.Cleanup(func() { _ = ro.Close() })
	if _, ok := ScratchStoreIdentity(ro); ok {
		t.Fatal("read-only store reported scratch identity")
	}

	sA := &Session{ID: "sess-del-A", Provider: "mock", Model: "mock"}
	sB := &Session{ID: "sess-del-B", Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(ctx, sA))
	must.NoErr(t, store.Create(ctx, sB))

	storeID, ok := ScratchStoreIdentity(NewLoggingStore(store, nil))
	if !ok || storeID == "" {
		t.Fatal("writable store did not return scratch identity")
	}

	scopeA, err := scratch.NewScope(scratch.ScopeOptions{StoreIdentity: storeID, SessionID: sA.ID})
	must.NoErr(t, err)
	scopeB, err := scratch.NewScope(scratch.ScopeOptions{StoreIdentity: storeID, SessionID: sB.ID})
	must.NoErr(t, err)

	dirA, err := scopeA.EnsureDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(dirA, "notes.txt"), []byte("a"), 0o600))
	dirB, err := scopeB.EnsureDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(dirB, "notes.txt"), []byte("b"), 0o600))

	must.NoErr(t, store.Delete(ctx, sA.ID))
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("deleted session scratch dir survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dirB, "notes.txt")); err != nil {
		t.Fatalf("sibling session scratch dir was affected: %v", err)
	}
}

func TestSpillCounterMigrationFromV86(t *testing.T) {
	ctx := t.Context()
	fresh, _ := newBranchTestStore(t)
	migrated, existing := newBranchTestStore(t)
	message := addBranchTestMessage(t, migrated, existing.ID, core.UserText("preserved-v86"))

	// Synthetic v86 fixture: v87 adds only session_spill_counters without backfill.
	must.NoErr(t, must.ErrOf(migrated.db.Exec(`DROP TABLE session_spill_counters; UPDATE schema_version SET version = 86`)))

	original := migrations
	t.Cleanup(func() { migrations = original })
	migrations = append([]migration(nil), original...)
	v87 := slices.IndexFunc(migrations, func(m migration) bool { return m.version == 87 })
	migrations[v87].up = func(db schemaExecutor) error {
		if err := spilldb.MigrateV87(db); err != nil {
			return err
		}
		return errors.New("injected v87 migration failure after DDL")
	}
	if err := initSchema(migrated.db); err == nil {
		t.Fatal("injected v87 failure was ignored")
	}
	var version int
	if err := migrated.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 86 {
		t.Fatalf("marker after rollback = %d, %v", version, err)
	}
	if exists, err := sqliteutil.TableExists(migrated.db, "session_spill_counters"); err != nil || exists {
		t.Fatalf("v87 DDL survived rollback: exists=%t, err=%v", exists, err)
	}

	migrations = original
	must.NoErr(t, initSchema(migrated.db))

	signature := func(db *sql.DB) []string {
		t.Helper()
		sig, err := sqliteutil.SchemaSignature(ctx, db)
		must.NoErr(t, err)
		return sig
	}
	if !reflect.DeepEqual(signature(fresh.db), signature(migrated.db)) {
		t.Fatal("fresh and migrated v87 schemas differ")
	}
	var text string
	if err := migrated.db.QueryRow(`SELECT text_content FROM messages WHERE id = ? AND session_id = ?`, message.ID, existing.ID).Scan(&text); err != nil || text != "preserved-v86" {
		t.Fatalf("v86 message after upgrade = %q, %v", text, err)
	}
	n, err := migrated.ReserveSpillNumber(ctx, existing.ID)
	if err != nil || n != 1 {
		t.Fatalf("migration did not enable spill counter: %d, %v", n, err)
	}
}
