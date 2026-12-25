package filetrack

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"

	_ "modernc.org/sqlite"
)

func TestFiletrackMigrationListInvariants(t *testing.T) {
	list := make([]sqliteutil.Migration, len(filetrackMigrations))
	for i, migration := range filetrackMigrations {
		list[i] = sqliteutil.Migration{Version: migration.version, Description: migration.description, Up: migration.up}
	}
	must.NoErr(t, sqliteutil.ValidateMigrations(list, 2, schemaVersion, true))
}

func TestFiletrackFreshAndCurrentPathsRunZeroMigrationCallbacks(t *testing.T) {
	original := filetrackMigrations
	filetrackMigrations = append([]filetrackMigration(nil), original...)
	callbacks := 0
	for i := range filetrackMigrations {
		up := filetrackMigrations[i].up
		filetrackMigrations[i].up = func(tx sqliteutil.Executor) error {
			callbacks++
			return up(tx)
		}
	}
	defer func() { filetrackMigrations = original }()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fast.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initSchema(db))
	must.NoErr(t, initSchema(db))
	if callbacks != 0 {
		t.Fatalf("fresh/current paths ran %d migration callbacks", callbacks)
	}
}

func TestFiletrackMigrationRejectsFutureVersionBeforeWrites(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "history.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initSchema(db))
	must.NoErr(t, must.ErrOf(db.Exec(`UPDATE schema_version SET version = ?`, schemaVersion+1)))
	err = initSchema(db)
	if err == nil || !strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("future version error = %v", err)
	}
	var version int
	if err := db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != schemaVersion+1 {
		t.Fatalf("future marker=%d err=%v", version, err)
	}
}

func TestFiletrackConcurrentBootstrapPublishesOneMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent.db")
	dbs := make([]*sql.DB, 2)
	for i := range dbs {
		var err error
		dbs[i], err = sql.Open("sqlite", path)
		must.NoErr(t, err)
		defer dbs[i].Close()
		must.NoErr(t, must.ErrOf(dbs[i].Exec(`PRAGMA busy_timeout=5000`)))
	}
	start := make(chan struct{})
	errs := make(chan error, len(dbs))
	var ready sync.WaitGroup
	ready.Add(len(dbs))
	for _, db := range dbs {
		go func(db *sql.DB) {
			ready.Done()
			<-start
			errs <- initSchema(db)
		}(db)
	}
	ready.Wait()
	close(start)
	for range dbs {
		must.NoErr(t, <-errs)
	}
	var rows, version int
	must.NoErr(t, dbs[0].QueryRow(`SELECT COUNT(*),MAX(version) FROM schema_version`).Scan(&rows, &version))
	if rows != 1 || version != schemaVersion {
		t.Fatalf("marker rows=%d version=%d", rows, version)
	}
}

func TestFiletrackMigrationNormalizesDuplicateMarkerAndPreservesData(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy.db"))
	must.NoErr(t, err)
	defer db.Close()
	seed := `
	CREATE TABLE schema_version(version INTEGER NOT NULL);
	INSERT INTO schema_version VALUES(1),(1);
	CREATE TABLE blobs(hash TEXT PRIMARY KEY,size INTEGER NOT NULL,compression TEXT NOT NULL DEFAULT 'gzip',data BLOB NOT NULL,created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP);
	CREATE TABLE file_changes(
		id INTEGER PRIMARY KEY AUTOINCREMENT, session_id TEXT NOT NULL, seq INTEGER NOT NULL,
		path TEXT NOT NULL, kind TEXT NOT NULL CHECK(kind IN ('create','modify','delete')),
		tool_name TEXT, tool_call_id TEXT, before_hash TEXT, after_hash TEXT,
		before_size INTEGER NOT NULL DEFAULT 0, after_size INTEGER NOT NULL DEFAULT 0,
		adds INTEGER NOT NULL DEFAULT 0, dels INTEGER NOT NULL DEFAULT 0,
		truncated INTEGER NOT NULL DEFAULT 0, is_binary INTEGER NOT NULL DEFAULT 0,
		created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP, UNIQUE(session_id,seq)
	);
	INSERT INTO file_changes(session_id,seq,path,kind) VALUES('s',1,'a.txt','create');`
	must.NoErr(t, must.ErrOf(db.Exec(seed)))
	must.NoErr(t, initSchema(db))
	var rows, version int
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*), MAX(version) FROM schema_version`).Scan(&rows, &version))
	if rows != 1 || version != schemaVersion {
		t.Fatalf("marker rows=%d version=%d", rows, version)
	}
	var path string
	var runID sql.NullString
	must.NoErr(t, db.QueryRow(`SELECT path,run_id FROM file_changes WHERE session_id='s'`).Scan(&path, &runID))
	if path != "a.txt" || runID.Valid {
		t.Fatalf("preserved row path=%q run_id=%v", path, runID)
	}

	fresh, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fresh.db"))
	must.NoErr(t, err)
	defer fresh.Close()
	must.NoErr(t, initSchema(fresh))
	freshSignature, err := sqliteutil.SchemaSignature(context.Background(), fresh)
	must.NoErr(t, err)
	migratedSignature, err := sqliteutil.SchemaSignature(context.Background(), db)
	must.NoErr(t, err)
	if !reflect.DeepEqual(freshSignature, migratedSignature) {
		t.Fatalf("fresh and v1-migrated file history schemas differ")
	}
}
