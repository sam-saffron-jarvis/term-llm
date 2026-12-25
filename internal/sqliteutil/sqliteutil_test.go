package sqliteutil

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWithImmediateMigrationTxCommitAndRollback(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "migrations.db"))
	must.NoErr(t, err)
	defer db.Close()
	ctx := context.Background()
	must.NoErr(t, WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		_, err := exec.Exec("CREATE TABLE committed (id INTEGER PRIMARY KEY)")
		return err
	}), "commit migration")
	must.NoErr(t, must.ErrOf(db.Exec("INSERT INTO committed(id) VALUES (1)")), "committed table unavailable")

	wantErr := errors.New("stop migration")
	if err := WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		if _, err := exec.Exec("CREATE TABLE rolled_back (id INTEGER)"); err != nil {
			return err
		}
		return wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("rollback migration error = %v, want %v", err, wantErr)
	}
	if _, err := db.Exec("SELECT * FROM rolled_back"); err == nil {
		t.Fatal("rolled-back table still exists")
	}
	must.NoErr(t, WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		_, err := exec.Exec("CREATE TABLE reused_after_rollback (id INTEGER)")
		return err
	}), "reuse after rollback")
}

func TestWithImmediateMigrationTxCancellationRollsBack(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cancel.db"))
	must.NoErr(t, err)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	wantErr := errors.New("callback stopped")
	err = WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		if _, err := exec.Exec("CREATE TABLE canceled (id INTEGER)"); err != nil {
			return err
		}
		cancel()
		return wantErr
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("error = %v, want callback error", err)
	}
	if _, err := db.Exec("SELECT * FROM canceled"); err == nil {
		t.Fatal("canceled transaction was not rolled back")
	}
}

func TestWithImmediateMigrationTxExpiredContextBeforeCommitRollsBack(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "cancel-before-commit.db"))
	must.NoErr(t, err)
	defer db.Close()
	ctx, cancel := context.WithCancel(context.Background())
	err = WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		if _, err := exec.Exec("CREATE TABLE canceled_before_commit (id INTEGER)"); err != nil {
			return err
		}
		cancel()
		return nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if strings.Contains(err.Error(), "rollback migration transaction") {
		t.Fatalf("unexpected rollback failure: %v", err)
	}
	if _, err := db.Exec("SELECT * FROM canceled_before_commit"); err == nil {
		t.Fatal("transaction committed despite canceled context")
	}
	must.NoErr(t, WithImmediateMigrationTx(context.Background(), db, func(exec Executor) error {
		_, err := exec.Exec("CREATE TABLE reused_after_cancel (id INTEGER)")
		return err
	}), "subsequent migration failed")
}

type commitCancelStubConn struct {
	onCommit func()
	queries  []string
}

func (c *commitCancelStubConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (c *commitCancelStubConn) Close() error                        { return nil }
func (c *commitCancelStubConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *commitCancelStubConn) ExecContext(ctx context.Context, query string, _ []driver.NamedValue) (driver.Result, error) {
	c.queries = append(c.queries, query)
	if query == "COMMIT" && c.onCommit != nil {
		c.onCommit()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return driver.RowsAffected(0), nil
}

type commitCancelStubConnector struct{ conn *commitCancelStubConn }

func (c commitCancelStubConnector) Connect(context.Context) (driver.Conn, error) { return c.conn, nil }
func (c commitCancelStubConnector) Driver() driver.Driver                        { return nil }

func TestWithImmediateMigrationTxCommitIgnoresMidCommitCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	conn := &commitCancelStubConn{onCommit: cancel}
	db := sql.OpenDB(commitCancelStubConnector{conn: conn})
	defer db.Close()

	must.NoErr(t, WithImmediateMigrationTx(ctx, db, func(exec Executor) error {
		_, err := exec.Exec("INSERT INTO items VALUES (1)")
		return err
	}), "WithImmediateMigrationTx() error")
	want := []string{"BEGIN IMMEDIATE", "INSERT INTO items VALUES (1)", "COMMIT"}
	if !slices.Equal(conn.queries, want) {
		t.Fatalf("queries = %v, want %v", conn.queries, want)
	}
}

func TestWithImmediateMigrationTxBusyTimeout(t *testing.T) {
	path := filepath.Join(t.TempDir(), "busy.db")
	db1, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db1.Close()
	db2, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db2.Close()
	for _, db := range []*sql.DB{db1, db2} {
		must.NoErr(t, must.ErrOf(db.Exec(`PRAGMA busy_timeout = 10`)))
	}
	conn, err := db1.Conn(context.Background())
	must.NoErr(t, err)
	defer conn.Close()
	must.NoErr(t, must.ErrOf(conn.ExecContext(context.Background(), "BEGIN IMMEDIATE")))
	defer conn.ExecContext(context.Background(), "ROLLBACK")

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err = WithImmediateMigrationTx(ctx, db2, func(Executor) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "begin immediate migration transaction") {
		t.Fatalf("busy error = %v", err)
	}
}

func TestValidateMigrations(t *testing.T) {
	valid := []Migration{
		{Version: 1, Description: "one", Up: func(Executor) error { return nil }},
		{Version: 2, Description: "two", Up: func(Executor) error { return nil }},
	}
	must.NoErr(t, ValidateMigrations(valid, 1, 2, true), "valid migrations")
	cases := []struct {
		name       string
		migrations []Migration
		target     int
	}{
		{"duplicate", []Migration{valid[0], valid[0]}, 1},
		{"hole", []Migration{valid[0], {Version: 3, Description: "three", Up: valid[0].Up}}, 3},
		{"empty description", []Migration{{Version: 1, Up: valid[0].Up}}, 1},
		{"nil callback", []Migration{{Version: 1, Description: "one"}}, 1},
		{"wrong target", valid, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateMigrations(tc.migrations, 1, tc.target, true); err == nil {
				t.Fatal("validation unexpectedly succeeded")
			}
		})
	}
}

func TestSchemaPredicates(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "predicates.db"))
	must.NoErr(t, err)
	defer db.Close()
	err = WithImmediateMigrationTx(context.Background(), db, func(exec Executor) error {
		if _, err := exec.Exec(`CREATE TABLE things (id INTEGER PRIMARY KEY, value TEXT)`); err != nil {
			return err
		}
		checks := []struct {
			name string
			fn   func() (bool, error)
		}{
			{"table", func() (bool, error) { return TableExists(exec, "things") }},
			{"column", func() (bool, error) { return ColumnExists(exec, "things", "value") }},
		}
		for _, check := range checks {
			exists, err := check.fn()
			if err != nil || !exists {
				return errors.New(check.name + " predicate failed")
			}
		}
		if count, err := UserTableCount(exec); err != nil || count != 1 {
			return errors.New("user table count failed")
		}
		if _, err := ColumnExists(exec, "things; DROP TABLE things", "value"); err == nil {
			return errors.New("unsafe identifier accepted")
		}
		return nil
	})
	must.NoErr(t, err)
}

func TestNormalizeSchemaSQLPreservesCommasInStringDefaults(t *testing.T) {
	got := normalizeSchemaSQL(`CREATE TABLE example (z TEXT DEFAULT 'a,b', a INTEGER)`)
	want := `CREATE TABLE example(a INTEGER,z TEXT DEFAULT 'a,b')`
	if got != want {
		t.Fatalf("normalized SQL = %q, want %q", got, want)
	}
}

func TestResolveDBPathOverride(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("DB_DIR", "nested")
	defaultPath := func() (string, error) { return "default.db", nil }
	if got, err := ResolveDBPathOverride("", defaultPath); err != nil || got != "default.db" {
		t.Fatalf("empty override = %q, %v", got, err)
	}
	if got, err := ResolveDBPathOverride(":memory:", defaultPath); err != nil || got != ":memory:" {
		t.Fatalf("memory override = %q, %v", got, err)
	}
	got, err := ResolveDBPathOverride("~/$DB_DIR/store.db", defaultPath)
	must.NoErr(t, err)
	want := filepath.Join(home, "nested", "store.db")
	if got != want {
		t.Fatalf("expanded override = %q, want %q", got, want)
	}
}
