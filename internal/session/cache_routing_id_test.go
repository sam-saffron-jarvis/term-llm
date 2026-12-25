package session

import (
	"database/sql"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCacheRoutingIDMigrationV74(t *testing.T) {
	ctx := t.Context()
	openFresh := func(path string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", path)
		must.NoErr(t, err)
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		must.NoErr(t, initSchema(db))
		return db
	}
	fresh := openFresh(filepath.Join(t.TempDir(), "fresh.db"))
	path := filepath.Join(t.TempDir(), "upgrade.db")
	upgrade := openFresh(path)
	// Synthetic v73 fixture: remove the only v74 schema change and pin the
	// released marker so opening this database exercises the upgrade path.
	must.NoErr(t, must.ErrOf(upgrade.Exec(`ALTER TABLE sessions DROP COLUMN cache_routing_id;
		UPDATE schema_version SET version = 73;
		INSERT INTO sessions(id,name,provider,model,created_at,updated_at)
		VALUES('legacy','preserved','mock','mock',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)))
	ro, err := NewSQLiteStore(Config{Path: path, ReadOnly: true})
	must.NoErr(t, err)
	defer ro.Close()
	row, err := ro.Get(ctx, "legacy")
	if err != nil || row == nil || row.Name != "preserved" || row.CacheRoutingID != "" || ro.hasCacheRoutingID {
		t.Fatalf("read-only v73 session = %#v, err = %v", row, err)
	}
	must.NoErr(t, must.ErrOf(upgrade.Exec(`CREATE TRIGGER fail_publish BEFORE UPDATE ON schema_version
		BEGIN SELECT RAISE(ABORT, 'injected marker failure'); END`)))
	if err := initSchema(upgrade); err == nil || !strings.Contains(err.Error(), "injected marker failure") {
		t.Fatalf("migration error = %v, want marker failure", err)
	}
	var marker int
	if err := upgrade.QueryRow(`SELECT version FROM schema_version`).Scan(&marker); err != nil || marker != 73 {
		t.Fatalf("marker after rollback = %d, err = %v", marker, err)
	}
	if exists, err := sqliteutil.ColumnExists(upgrade, "sessions", "cache_routing_id"); err != nil || exists {
		t.Fatalf("column after rollback exists = %v, err = %v", exists, err)
	}
	must.NoErr(t, must.ErrOf(upgrade.Exec(`DROP TRIGGER fail_publish`)))
	must.NoErr(t, initSchema(upgrade), "retry migration")
	var name, routingID string
	if err := upgrade.QueryRow(`SELECT name,cache_routing_id FROM sessions WHERE id='legacy'`).Scan(&name, &routingID); err != nil || name != "preserved" || routingID != "" {
		t.Fatalf("migrated name/routing ID = %q/%q, err = %v", name, routingID, err)
	}
	if err := upgrade.QueryRow(`SELECT version FROM schema_version`).Scan(&marker); err != nil || marker != schemaVersion {
		t.Fatalf("migrated marker = %d, err = %v", marker, err)
	}
	want, err := sqliteutil.SchemaSignature(ctx, fresh)
	must.NoErr(t, err)
	got, err := sqliteutil.SchemaSignature(ctx, upgrade)
	must.NoErr(t, err)
	if !slices.Equal(got, want) || !slices.Contains(got, `column|sessions|cache_routing_id|TEXT|1|true:''|0`) {
		t.Fatal("v74 migration did not create the same not-null, empty-default cache routing ID column as a fresh schema")
	}
}

// A pre-release v74 created the column as prompt_cache_key. v75 renames it in
// place, keeping stored values, so the result matches a fresh schema.
func TestRenamePromptCacheKeyMigrationV75(t *testing.T) {
	ctx := t.Context()
	open := func(name string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), name))
		must.NoErr(t, err)
		db.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = db.Close() })
		must.NoErr(t, initSchema(db))
		return db
	}
	fresh, upgrade := open("fresh.db"), open("upgrade.db")
	must.NoErr(t, must.ErrOf(upgrade.Exec(`ALTER TABLE sessions RENAME COLUMN cache_routing_id TO prompt_cache_key;
		UPDATE schema_version SET version = 74;
		INSERT INTO sessions(id,name,provider,model,created_at,updated_at,prompt_cache_key)
		VALUES('forked','kept','mock','mock',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP,'parent-session')`)))
	must.NoErr(t, initSchema(upgrade), "migrate")
	var routingID string
	if err := upgrade.QueryRow(`SELECT cache_routing_id FROM sessions WHERE id='forked'`).Scan(&routingID); err != nil || routingID != "parent-session" {
		t.Fatalf("renamed routing ID = %q, err = %v", routingID, err)
	}
	var marker int
	if err := upgrade.QueryRow(`SELECT version FROM schema_version`).Scan(&marker); err != nil || marker != schemaVersion {
		t.Fatalf("marker = %d, err = %v", marker, err)
	}
	want, err := sqliteutil.SchemaSignature(ctx, fresh)
	must.NoErr(t, err)
	got, err := sqliteutil.SchemaSignature(ctx, upgrade)
	must.NoErr(t, err)
	if !slices.Equal(got, want) {
		t.Fatalf("renamed schema differs from fresh schema:\n got %v\nwant %v", got, want)
	}
}

func TestCreateBranchInheritsCacheRoutingID(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	store := openTestStore(t, path)
	root := &Session{ID: "root-session", Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(ctx, root))
	opts := CreateBranchOptions{IdempotencyKey: "same-branch"}
	child, err := store.CreateBranch(ctx, root.ID, opts)
	must.NoErr(t, err)
	grandchild, err := store.CreateBranch(ctx, child.Session.ID, CreateBranchOptions{})
	must.NoErr(t, err)
	ro, err := NewSQLiteStore(Config{Path: path, ReadOnly: true})
	must.NoErr(t, err)
	defer ro.Close()
	checkRoutingID := func(store *SQLiteStore, id, want string) *Session {
		t.Helper()
		got, err := store.Get(ctx, id)
		if err != nil || got == nil || got.CacheRoutingID != want {
			t.Fatalf("Get(%q) = %#v, err = %v, want cache routing ID %q", id, got, err, want)
		}
		return got
	}
	checkRoutingID(store, root.ID, "")
	checkRoutingID(ro, child.Session.ID, root.ID)
	checkRoutingID(ro, grandchild.Session.ID, root.ID)
	child.Session.CacheRoutingID, child.Session.Name = "", "updated"
	must.NoErr(t, store.Update(ctx, child.Session))
	checkRoutingID(store, child.Session.ID, root.ID)
	child.Session.CacheRoutingID = "unrelated-session"
	child.Session.LastTotalTokens = 100
	must.NoErr(t, store.UpdateWithContextEstimate(ctx, child.Session))
	checkRoutingID(store, child.Session.ID, root.ID)

	// Simulate a legacy/administrative change to the source's effective routing ID.
	// Replay must return the already-created child, not re-inherit from the source.
	must.NoErr(t, must.ErrOf(store.db.Exec(`UPDATE sessions SET cache_routing_id='different' WHERE id=?`, root.ID)))
	replay, err := store.CreateBranch(ctx, root.ID, opts)
	if err != nil || !replay.Reused || replay.Session == nil || replay.Session.ID != child.Session.ID || replay.Session.CacheRoutingID != root.ID || replay.Session.Name != "updated" {
		t.Fatalf("replay = %+v, err = %v, want original child and routing ID", replay, err)
	}
}

func TestApplyCompactionRotatesStoredCacheRoutingID(t *testing.T) {
	ctx := t.Context()
	base := openTestStore(t, ":memory:")
	// Exercise the production wrapper and ensure it forwards the result routing ID.
	store := NewLoggingStore(base, nil)
	sess := seedContextStateSession(t, ctx, store)
	routingIDPattern := regexp.MustCompile(`^[0-9]{8}-[0-9]{6}-[a-f0-9]{16}$`)
	previous := sess.ID
	for n := 1; n <= 2; n++ {
		result := (engine.CompactionEnv{}).CompactionResultFromBriefPrepared("", "summary", engine.PreparedCompactionContext{}, 0, engine.DefaultCompactionConfig())
		routingID := result.CacheRoutingID
		if !routingIDPattern.MatchString(routingID) || routingID == previous {
			t.Fatalf("compaction %d generated routing ID %q, previous routing ID %q", n, routingID, previous)
		}
		_, _, refreshed, err := ApplyCompaction(ctx, store, sess, nil, result)
		if err != nil || refreshed.CacheRoutingID != routingID {
			t.Fatalf("ApplyCompaction: session = %+v, error = %v, want routing ID %q", refreshed, err, routingID)
		}
		stored, err := base.Get(ctx, sess.ID)
		if err != nil || stored.CacheRoutingID != routingID || stored.CompactionSeq < 0 || stored.CompactionCount != n {
			t.Fatalf("Get: session = %+v, error = %v, want routing ID %q and boundary %d", stored, err, routingID, n)
		}
		sess, previous = refreshed, routingID
	}
}

func TestCompactionCacheRoutingIDRollsBackWithBoundary(t *testing.T) {
	ctx := t.Context()
	store, sess := newBranchTestStore(t)
	row := *NewMessage(sess.ID, core.UserText("summary"), -1)
	must.NoErr(t, store.CompactMessages(ctx, sess.ID, []Message{row}))
	before, err := store.Get(ctx, sess.ID)
	if err != nil || before.CacheRoutingID == "" {
		t.Fatalf("first compaction: session = %+v, error = %v", before, err)
	}
	must.NoErr(t, must.ErrOf(store.db.Exec(`CREATE TRIGGER reject_cache_rotation BEFORE UPDATE OF cache_routing_id ON sessions
		BEGIN SELECT RAISE(ABORT, 'injected cache rotation failure'); END`)))
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("second summary")}}
	if _, _, _, err := ApplyCompaction(ctx, store, before, nil, result); err == nil || !strings.Contains(err.Error(), "injected cache rotation failure") {
		t.Fatalf("ApplyCompaction: error = %v, want injected failure", err)
	}
	after, err := store.Get(ctx, sess.ID)
	if err != nil || after.CacheRoutingID != before.CacheRoutingID || after.CompactionSeq != before.CompactionSeq || after.CompactionCount != before.CompactionCount {
		t.Fatalf("compaction metadata changed on failure: before = %+v, after = %+v, error = %v", before, after, err)
	}
	rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("compaction insert was not rolled back: rows = %v, error = %v", rows, err)
	}
}

func TestApplyCompactionWithoutCacheRoutingIDColumn(t *testing.T) {
	ctx := t.Context()
	store, sess := newBranchTestStore(t)
	must.NoErr(t, must.ErrOf(store.db.Exec(`ALTER TABLE sessions DROP COLUMN cache_routing_id`)))
	// Writable stores normally migrate first; exercise the compatibility guard
	// against an actual missing column rather than only toggling the feature flag.
	store.hasCacheRoutingID = false
	result := &engine.CompactionResult{NewMessages: []core.Message{core.UserText("summary")}}
	_, _, refreshed, err := ApplyCompaction(ctx, store, sess, nil, result)
	if err != nil || refreshed.CompactionCount != 1 || refreshed.CacheRoutingID == "" || refreshed.CacheRoutingID != result.CacheRoutingID {
		t.Fatalf("ApplyCompaction: session = %+v, error = %v, want compacted session with in-memory routing ID %q", refreshed, err, result.CacheRoutingID)
	}
	stored, err := store.Get(ctx, sess.ID)
	if err != nil || stored.CompactionCount != 1 || stored.CacheRoutingID != "" {
		t.Fatalf("Get: session = %+v, error = %v, want compacted session without a stored routing ID", stored, err)
	}
}

func TestCreateBranchUsesCacheRoutingIDForActiveGeneration(t *testing.T) {
	ctx := t.Context()
	store, parent := newBranchTestStore(t)
	before := addBranchTestMessage(t, store, parent.ID, core.UserText("before compaction"))
	result := (engine.CompactionEnv{}).CompactionResultFromBriefPrepared("", "summary", engine.PreparedCompactionContext{}, 0, engine.DefaultCompactionConfig())
	if _, _, _, err := ApplyCompaction(ctx, store, parent, nil, result); err != nil {
		t.Fatal(err)
	}
	after := addBranchTestMessage(t, store, parent.ID, core.UserText("after compaction"))
	for _, tc := range []struct {
		name      string
		anchor    int64
		routingID string
	}{
		{"pre-boundary", before.ID, ""},
		{"post-boundary", after.ID, result.CacheRoutingID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			branch, err := store.CreateBranch(ctx, parent.ID, CreateBranchOptions{AnchorMessageID: tc.anchor})
			if err != nil || branch.Session.CacheRoutingID != tc.routingID {
				t.Fatalf("CreateBranch: session = %+v, error = %v, want routing ID %q", branch.Session, err, tc.routingID)
			}
		})
	}
}
