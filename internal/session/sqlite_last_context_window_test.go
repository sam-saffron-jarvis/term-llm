package session

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/session/modelevidence"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func lastContextWindowV69Fixture(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initSchema(db))
	must.NoErr(t, must.ErrOf(db.Exec(`ALTER TABLE sessions DROP COLUMN last_context_window; UPDATE schema_version SET version=69;
 INSERT INTO sessions(id,provider,model,created_at,updated_at) VALUES('legacy','mock','mock',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);`)))
}

func TestLastContextWindowMigrationV70(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.db")
	lastContextWindowV69Fixture(t, path)
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initSchema(db))
	var v, w int
	if err := db.QueryRow(`SELECT version FROM schema_version`).Scan(&v); err != nil || v != schemaVersion {
		t.Fatalf("version=%d err=%v", v, err)
	}
	if err := db.QueryRow(`SELECT last_context_window FROM sessions WHERE id='legacy'`).Scan(&w); err != nil || w != 0 {
		t.Fatalf("window=%d err=%v", w, err)
	}
	// Idempotent.
	must.NoErr(t, modelevidence.MigrateContextWindowV70(db))
	ok, err := sqliteutil.ColumnExists(db, "sessions", "last_context_window")
	if err != nil || !ok {
		t.Fatalf("column exists=%v err=%v", ok, err)
	}
}

func TestLastContextWindowFreshSchemaAndV69ReadOnly(t *testing.T) {
	fresh := filepath.Join(t.TempDir(), "fresh.db")
	store, err := NewSQLiteStore(Config{Path: fresh})
	must.NoErr(t, err)
	ok, err := sqliteutil.ColumnExists(store.db, "sessions", "last_context_window")
	if err != nil || !ok {
		t.Fatalf("fresh column exists=%v err=%v", ok, err)
	}
	_ = store.Close()

	old := filepath.Join(t.TempDir(), "old.db")
	lastContextWindowV69Fixture(t, old)
	ro, err := NewSQLiteStore(Config{Path: old, ReadOnly: true})
	must.NoErr(t, err)
	defer ro.Close()
	if ro.hasLastContextWindow {
		t.Fatal("read-only v69 store must not report last_context_window")
	}
	got, err := ro.Get(context.Background(), "legacy")
	if err != nil || got == nil || got.ID != "legacy" {
		t.Fatalf("read-only Get on v69 db: %+v err=%v", got, err)
	}
	var v int
	if err := ro.db.QueryRow(`SELECT version FROM schema_version`).Scan(&v); err != nil || v != 69 {
		t.Fatalf("read-only open changed version=%d err=%v", v, err)
	}
}

func columnInfo(t *testing.T, db *sql.DB) (typ string, notNull int, dflt sql.NullString) {
	t.Helper()
	rows, err := db.Query(`PRAGMA table_info(sessions)`)
	must.NoErr(t, err)
	defer rows.Close()
	for rows.Next() {
		var cid, pk int
		var name, ty string
		var nn int
		var d sql.NullString
		must.NoErr(t, rows.Scan(&cid, &name, &ty, &nn, &d, &pk))
		if name == "last_context_window" {
			return ty, nn, d
		}
	}
	t.Fatal("last_context_window column missing")
	return
}

func TestLastContextWindowFreshAndMigratedSchemaEquivalent(t *testing.T) {
	open := func(path string) *sql.DB {
		db, err := sql.Open("sqlite", path)
		must.NoErr(t, err)
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	fresh := open(filepath.Join(t.TempDir(), "fresh.db"))
	must.NoErr(t, initSchema(fresh))
	oldPath := filepath.Join(t.TempDir(), "old.db")
	lastContextWindowV69Fixture(t, oldPath)
	migrated := open(oldPath)
	must.NoErr(t, initSchema(migrated))
	ft, fn, fd := columnInfo(t, fresh)
	mt, mn, md := columnInfo(t, migrated)
	if ft != mt || fn != mn || fd != md {
		t.Fatalf("fresh (%s,%d,%v) != migrated (%s,%d,%v)", ft, fn, fd, mt, mn, md)
	}
	if ft != "INTEGER" || fn != 1 || !fd.Valid || fd.String != "0" {
		t.Fatalf("unexpected definition (%s,%d,%v)", ft, fn, fd)
	}
	// Default applies to inserts that omit the column.
	var w int
	must.NoErr(t, must.ErrOf(fresh.Exec(`INSERT INTO sessions(id,provider,model,created_at,updated_at) VALUES('d','mock','mock',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)))
	if err := fresh.QueryRow(`SELECT last_context_window FROM sessions WHERE id='d'`).Scan(&w); err != nil || w != 0 {
		t.Fatalf("default window=%d err=%v", w, err)
	}
	// NOT NULL is enforced.
	if _, err := fresh.Exec(`UPDATE sessions SET last_context_window=NULL WHERE id='d'`); err == nil {
		t.Fatal("expected NOT NULL violation")
	}
}

func TestLastContextWindowMigrationErrorPaths(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err)
	db.SetMaxOpenConns(1)
	defer db.Close()
	// No sessions table: ALTER must fail with wrapped context.
	if err := modelevidence.MigrateContextWindowV70(db); err == nil {
		t.Fatal("expected error without sessions table")
	}
	// Closed database surfaces the inspection error.
	_ = db.Close()
	if err := modelevidence.MigrateContextWindowV70(db); err == nil {
		t.Fatal("expected error on closed db")
	}
}
