package session

import (
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session/codecelldb"
	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCodeCellIDBranchReservations(t *testing.T) {
	ctx := t.Context()
	store, source := newBranchTestStore(t)
	check := func(id, cellID string, want bool) {
		t.Helper()
		if got, err := store.ReserveCodeCellID(ctx, id, cellID); got != want || err != nil {
			t.Fatalf("reserve %s in %s = %t, %v; want %t", cellID, id, got, err, want)
		}
	}
	check(source.ID, "s3k9x", true)
	branch, err := store.CreateBranch(ctx, source.ID, CreateBranchOptions{})
	must.NoErr(t, err)
	check(branch.Session.ID, "s3k9x", false)
	check(branch.Session.ID, "s3k9y", true)
	check(source.ID, "s3k9y", true)
	must.NoErr(t, store.Delete(ctx, source.ID))
	check(branch.Session.ID, "s3k9x", false)
	if _, err := CodeCellIDReserver(NewLoggingStore(store, nil))(ctx, source.ID, "s3k9z"); !errors.Is(err, core.ErrCodeModeCellSessionMissing) {
		t.Fatalf("missing session error = %v", err)
	}
}

func TestCodeCellIDUnsupportedStoreFallsBack(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "sessions.db")
	open := func(readOnly bool) *SQLiteStore {
		t.Helper()
		store, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: readOnly})
		must.NoErr(t, err)
		t.Cleanup(func() { _ = store.Close() })
		return store
	}
	writable := open(false)
	const sessionID = "reservation-test"
	must.NoErr(t, writable.Create(ctx, &Session{ID: sessionID}))
	check := func(t *testing.T, store *SQLiteStore) {
		t.Helper()
		if ok, err := CodeCellIDReserver(store)(ctx, sessionID, "s3k9x"); ok || !errors.Is(err, core.ErrCodeModeCellSessionMissing) {
			t.Fatalf("unavailable reservation should silently fall back: %t, %v", ok, err)
		}
	}
	t.Run("read-only", func(t *testing.T) { check(t, open(true)) })
	t.Run("no table", func(t *testing.T) {
		must.NoErr(t, must.ErrOf(writable.db.Exec(`DROP TABLE session_code_cells`)))
		writable.hasCodeCellIDs = false
		check(t, writable)
	})
}

func TestCodeCellIDMigrationFromV81(t *testing.T) {
	ctx := t.Context()
	fresh, _ := newBranchTestStore(t)
	migrated, existing := newBranchTestStore(t)
	message := addBranchTestMessage(t, migrated, existing.ID, core.UserText("preserved"))
	// Synthetic v81 fixture: v82 adds only this table and does not backfill.
	must.NoErr(t, must.ErrOf(migrated.db.Exec(`DROP TABLE session_code_cells; UPDATE schema_version SET version = 81`)))
	original := migrations
	t.Cleanup(func() { migrations = original })
	migrations = append([]migration(nil), original...)
	v82 := slices.IndexFunc(migrations, func(m migration) bool { return m.version == 82 })
	migrations[v82].up = func(db schemaExecutor) error {
		if err := codecelldb.MigrateV82(db); err != nil {
			return err
		}
		return errors.New("injected v82 migration failure after DDL")
	}
	if err := initSchema(migrated.db); err == nil {
		t.Fatal("injected migration failure was ignored")
	}
	var version int
	if err := migrated.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 81 {
		t.Fatalf("marker after failure = %d, %v", version, err)
	}
	if exists, err := sqliteutil.TableExists(migrated.db, "session_code_cells"); err != nil || exists {
		t.Fatalf("v82 DDL survived rollback: exists=%t, err=%v", exists, err)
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
		t.Fatal("fresh and migrated v82 schemas differ")
	}
	var text string
	if err := migrated.db.QueryRow(`SELECT text_content FROM messages WHERE id = ? AND session_id = ?`, message.ID, existing.ID).Scan(&text); err != nil || text != "preserved" {
		t.Fatalf("v81 message after upgrade = %q, %v", text, err)
	}
	if ok, err := migrated.ReserveCodeCellID(ctx, existing.ID, "s3k9x"); !ok || err != nil {
		t.Fatalf("migration did not enable reservation: %t, %v", ok, err)
	}
}
