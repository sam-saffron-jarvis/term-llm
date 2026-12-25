package memory

import (
	"context"
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"

	_ "modernc.org/sqlite"
)

func TestMemoryMigrationListInvariants(t *testing.T) {
	list := make([]sqliteutil.Migration, len(memoryMigrations))
	for i, migration := range memoryMigrations {
		list[i] = sqliteutil.Migration{Version: migration.version, Description: migration.description, Up: migration.up}
	}
	must.NoErr(t, sqliteutil.ValidateMigrations(list, 1, memorySchemaVersion, true))
}

func TestMemoryCurrentFastPathDoesNotAcquireWriteLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "current.db")
	store, err := NewStore(Config{Path: path})
	must.NoErr(t, err)
	must.NoErr(t, store.Close())
	db1, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db1.Close()
	db2, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db2.Close()
	conn, err := db1.Conn(context.Background())
	must.NoErr(t, err)
	defer conn.Close()
	must.NoErr(t, must.ErrOf(conn.ExecContext(context.Background(), `BEGIN IMMEDIATE`)))
	defer conn.ExecContext(context.Background(), `ROLLBACK`)
	must.NoErr(t, initSchema(db2), "current fast path attempted a write lock")
}

func TestMemoryFreshAndCurrentPathsRunZeroMigrationCallbacks(t *testing.T) {
	original := memoryMigrations
	memoryMigrations = append([]memoryMigration(nil), original...)
	callbacks := 0
	for i := range memoryMigrations {
		up := memoryMigrations[i].up
		memoryMigrations[i].up = func(tx schemaExecutor) error {
			callbacks++
			return up(tx)
		}
	}
	defer func() { memoryMigrations = original }()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fast.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initSchema(db))
	must.NoErr(t, initSchema(db))
	if callbacks != 0 {
		t.Fatalf("fresh/current paths ran %d migration callbacks", callbacks)
	}
}

func TestMemoryMigrationRejectsFutureVersionBeforeWrites(t *testing.T) {
	path := filepath.Join(t.TempDir(), "memory.db")
	store, err := NewStore(Config{Path: path})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.db.Exec(`UPDATE memory_meta SET value = ? WHERE key = ?`, memorySchemaVersion+1, memorySchemaVersionKey)))
	store.Close()

	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	defer db.Close()
	err = initSchema(db)
	if err == nil || !strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("future version error = %v", err)
	}
	var version string
	must.NoErr(t, db.QueryRow(`SELECT value FROM memory_meta WHERE key = ?`, memorySchemaVersionKey).Scan(&version))
	if version != strconv.Itoa(memorySchemaVersion+1) {
		t.Fatalf("future marker changed to %q", version)
	}
}

func TestMemoryFTSInitializationIsAtomicAndRetryable(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fts.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, must.ErrOf(db.Exec(schema)))
	must.NoErr(t, must.ErrOf(db.Exec(`INSERT INTO memory_meta(key,value) VALUES(?,?)`, memorySchemaVersionKey, strconv.Itoa(memorySchemaVersion))))
	must.NoErr(t, must.ErrOf(db.Exec(`INSERT INTO memory_fragments(id,agent,path,content,created_at,updated_at) VALUES('f','a','p','atomicneedle',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`)))
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER fail_fts_marker BEFORE INSERT ON memory_meta WHEN new.key='fts_initialized' BEGIN SELECT RAISE(ABORT,'injected marker failure'); END`)))
	if err := ensureFTSInitialized(db); err == nil {
		t.Fatal("FTS initialization unexpectedly succeeded")
	}
	var matches int
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*) FROM memory_fts WHERE memory_fts MATCH 'atomicneedle'`).Scan(&matches))
	if matches != 0 {
		t.Fatalf("failed initialization left %d FTS matches", matches)
	}
	must.NoErr(t, must.ErrOf(db.Exec(`DROP TRIGGER fail_fts_marker`)))
	must.NoErr(t, ensureFTSInitialized(db))
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*) FROM memory_fts WHERE memory_fts MATCH 'atomicneedle'`).Scan(&matches))
	if matches != 1 {
		t.Fatalf("retried initialization produced %d FTS matches", matches)
	}
}

func TestMemoryConcurrentBootstrapPublishesOneMarker(t *testing.T) {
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
	errs := make(chan error, 2)
	var ready sync.WaitGroup
	ready.Add(2)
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
	var rows int
	var version string
	must.NoErr(t, dbs[0].QueryRow(`SELECT COUNT(*),MAX(value) FROM memory_meta WHERE key=?`, memorySchemaVersionKey).Scan(&rows, &version))
	if rows != 1 || version != strconv.Itoa(memorySchemaVersion) {
		t.Fatalf("marker rows=%d version=%q", rows, version)
	}
}

func TestMemoryFreshBootstrapPublishesCurrentMarkerAndIndex(t *testing.T) {
	store, err := NewStore(Config{Path: filepath.Join(t.TempDir(), "fresh.db")})
	must.NoErr(t, err)
	defer store.Close()
	var version string
	must.NoErr(t, store.db.QueryRow(`SELECT value FROM memory_meta WHERE key = ?`, memorySchemaVersionKey).Scan(&version))
	if version != strconv.Itoa(memorySchemaVersion) {
		t.Fatalf("schema version = %q", version)
	}
	var indexCount int
	if err := store.db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name='idx_memory_embeddings_vector_search_cover'`).Scan(&indexCount); err != nil || indexCount != 1 {
		t.Fatalf("vector index count=%d err=%v", indexCount, err)
	}
}
