package jobs

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"

	_ "modernc.org/sqlite"
)

func TestJobsV2MigrationListInvariants(t *testing.T) {
	list := make([]sqliteutil.Migration, len(jobsV2Migrations))
	for i, migration := range jobsV2Migrations {
		list[i] = sqliteutil.Migration{Version: migration.version, Description: migration.description, Up: migration.up}
	}
	must.NoErr(t, sqliteutil.ValidateMigrations(list, 1, jobsV2SchemaVersion, true))
}

func TestJobsV2MigrationAddsByIDSummaryIndex(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "v1-jobs.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, execJobsV2Schema(db))
	must.NoErr(t, must.ErrOf(db.Exec(`DROP INDEX `+RunByIDSummaryIndexName)))
	must.NoErr(t, must.ErrOf(db.Exec(`UPDATE jobs_v2_schema_version SET version = 1`)))

	must.NoErr(t, initJobsV2Schema(context.Background(), db))
	var version, indexes int
	must.NoErr(t, db.QueryRow(`SELECT version FROM jobs_v2_schema_version`).Scan(&version))
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?`, RunByIDSummaryIndexName).Scan(&indexes))
	if version != jobsV2SchemaVersion || indexes != 1 {
		t.Fatalf("migrated version=%d by-id indexes=%d, want version=%d indexes=1", version, indexes, jobsV2SchemaVersion)
	}
}

func TestJobsV2FreshAndCurrentPathsRunZeroMigrationCallbacks(t *testing.T) {
	original := jobsV2Migrations
	jobsV2Migrations = append([]jobsV2Migration(nil), original...)
	callbacks := 0
	for i := range jobsV2Migrations {
		up := jobsV2Migrations[i].up
		jobsV2Migrations[i].up = func(tx sqliteutil.Executor) error {
			callbacks++
			return up(tx)
		}
	}
	defer func() { jobsV2Migrations = original }()
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fast.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, initJobsV2Schema(context.Background(), db))
	must.NoErr(t, initJobsV2Schema(context.Background(), db))
	if callbacks != 0 {
		t.Fatalf("fresh/current paths ran %d migration callbacks", callbacks)
	}
}

func TestJobsV2MigrationRejectsFutureVersionBeforeWrites(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jobs.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, execJobsV2Schema(db))
	must.NoErr(t, must.ErrOf(db.Exec(`UPDATE jobs_v2_schema_version SET version = ?`, jobsV2SchemaVersion+1)))
	if err := initJobsV2Schema(context.Background(), db); err == nil || !strings.Contains(err.Error(), "newer than supported") {
		t.Fatalf("future version error = %v", err)
	}
	var version int
	must.NoErr(t, db.QueryRow(`SELECT version FROM jobs_v2_schema_version`).Scan(&version))
	if version != jobsV2SchemaVersion+1 {
		t.Fatalf("future marker changed to %d", version)
	}
}

func TestJobsV2MigrationFailureRollsBackSchemaAndMarker(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "rollback.db"))
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, execJobsV2Schema(db))
	must.NoErr(t, must.ErrOf(db.Exec(`DROP TABLE jobs_v2_schema_version`)))
	original := jobsV2Migrations
	jobsV2Migrations = append([]jobsV2Migration(nil), original...)
	originalUp := jobsV2Migrations[0].up
	jobsV2Migrations[0].up = func(tx sqliteutil.Executor) error {
		if err := originalUp(tx); err != nil {
			return err
		}
		if _, err := tx.Exec(`CREATE TABLE partial_jobs_migration(id INTEGER)`); err != nil {
			return err
		}
		return errors.New("injected jobs migration failure")
	}
	defer func() { jobsV2Migrations = original }()
	if err := initJobsV2Schema(context.Background(), db); err == nil {
		t.Fatal("migration unexpectedly succeeded")
	}
	var partial, marker int
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='partial_jobs_migration'`).Scan(&partial))
	must.NoErr(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='jobs_v2_schema_version'`).Scan(&marker))
	if partial != 0 || marker != 0 {
		t.Fatalf("rollback left partial table=%d marker table=%d", partial, marker)
	}
}

func TestJobsV2ConcurrentBootstrapPublishesOneMarker(t *testing.T) {
	path := filepath.Join(t.TempDir(), "concurrent-jobs.db")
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
			errs <- initJobsV2Schema(context.Background(), db)
		}(db)
	}
	ready.Wait()
	close(start)
	for range dbs {
		must.NoErr(t, <-errs)
	}
	var rows, version int
	must.NoErr(t, dbs[0].QueryRow(`SELECT COUNT(*),MAX(version) FROM jobs_v2_schema_version`).Scan(&rows, &version))
	if rows != 1 || version != jobsV2SchemaVersion {
		t.Fatalf("marker rows=%d version=%d", rows, version)
	}
}

func TestJobsV2MigrationRepairsEveryIndividualLegacyColumnHole(t *testing.T) {
	for _, column := range jobsV2LegacyColumns {
		t.Run(column.name, func(t *testing.T) {
			db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "hole.db"))
			must.NoErr(t, err)
			defer db.Close()
			must.NoErr(t, execJobsV2Schema(db))
			for _, statement := range []string{
				`DROP TABLE jobs_v2_schema_version`,
				`DROP INDEX IF EXISTS idx_job_runs_v2_summary_by_job_created`,
				`DROP INDEX IF EXISTS idx_job_runs_v2_summary_created`,
				`DROP INDEX IF EXISTS idx_job_runs_v2_summary_by_id`,
				`ALTER TABLE job_runs_v2 DROP COLUMN "` + column.name + `"`,
			} {
				if _, err := db.Exec(statement); err != nil {
					t.Fatalf("prepare synthetic %s hole: %v", column.name, err)
				}
			}
			must.NoErr(t, initJobsV2Schema(context.Background(), db))
			var found int
			rows, err := db.Query(`PRAGMA table_info(job_runs_v2)`)
			must.NoErr(t, err)
			for rows.Next() {
				var cid, notNull, pk int
				var name, typ string
				var defaultValue any
				must.NoErr(t, rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk))
				if name == column.name {
					found++
				}
			}
			rows.Close()
			if found != 1 {
				t.Fatalf("reconciled column %s count=%d", column.name, found)
			}
		})
	}
}

func TestJobsV2MigrationRepairsNonPrefixLegacyColumnHoles(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "legacy-jobs.db"))
	must.NoErr(t, err)
	defer db.Close()
	legacy := []string{
		jobsV2BootstrapStatements[0],
		`CREATE TABLE job_runs_v2 (
			id TEXT PRIMARY KEY, job_id TEXT NOT NULL REFERENCES jobs_v2(id) ON DELETE CASCADE,
			attempt INTEGER NOT NULL, trigger TEXT NOT NULL, scheduled_for TIMESTAMP NOT NULL,
			status TEXT NOT NULL, worker_id TEXT, session_id TEXT, started_at TIMESTAMP,
			finished_at TIMESTAMP, exit_code INTEGER, error TEXT, stdout TEXT, stderr TEXT,
			thinking TEXT, response TEXT, input_tokens INTEGER NOT NULL DEFAULT 0,
			created_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
			updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		jobsV2BootstrapStatements[4],
		`CREATE INDEX idx_job_runs_v2_job_id ON job_runs_v2(job_id, created_at DESC)`,
		`CREATE INDEX idx_job_run_events_v2_run_id ON job_run_events_v2(run_id, created_at, id)`,
	}
	for _, statement := range legacy {
		if _, err := db.Exec(statement); err != nil {
			t.Fatalf("seed legacy jobs schema: %v\n%s", err, statement)
		}
	}
	must.NoErr(t, must.ErrOf(db.Exec(`INSERT INTO jobs_v2(id,name,runner_type,runner_config,trigger_type,trigger_config) VALUES('j','job','program','{}','manual','{}')`)))
	must.NoErr(t, must.ErrOf(db.Exec(`INSERT INTO job_runs_v2(id,job_id,attempt,trigger,scheduled_for,status,session_id,input_tokens) VALUES('r','j',1,'manual',CURRENT_TIMESTAMP,'succeeded','session',7)`)))
	must.NoErr(t, initJobsV2Schema(context.Background(), db))
	for _, column := range jobsV2LegacyColumns {
		rows, err := db.Query(`PRAGMA table_info(job_runs_v2)`)
		must.NoErr(t, err)
		found := false
		for rows.Next() {
			var cid, notNull, pk int
			var name, typ string
			var defaultValue any
			must.NoErr(t, rows.Scan(&cid, &name, &typ, &notNull, &defaultValue, &pk))
			found = found || name == column.name
		}
		rows.Close()
		if !found {
			t.Fatalf("missing reconciled column %s", column.name)
		}
	}
	var sessionID string
	var inputTokens, truncated, turnCount, outputTokens int
	must.NoErr(t, db.QueryRow(`SELECT session_id,input_tokens,truncated,turn_count,output_tokens FROM job_runs_v2 WHERE id='r'`).Scan(&sessionID, &inputTokens, &truncated, &turnCount, &outputTokens))
	if sessionID != "session" || inputTokens != 7 || truncated != 0 || turnCount != 0 || outputTokens != 0 {
		t.Fatalf("legacy values/defaults = %q,%d,%d,%d,%d", sessionID, inputTokens, truncated, turnCount, outputTokens)
	}
	for _, index := range []string{RunSummaryIndexName, RunGlobalSummaryIndexName, RunByIDSummaryIndexName, "idx_job_run_events_v2_run_id_id"} {
		var count int
		if err := db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?`, index).Scan(&count); err != nil || count != 1 {
			t.Fatalf("current index %s count=%d err=%v", index, count, err)
		}
	}

	fresh, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "fresh-jobs.db"))
	must.NoErr(t, err)
	defer fresh.Close()
	must.NoErr(t, execJobsV2Schema(fresh))
	freshSignature, err := sqliteutil.SchemaSignature(context.Background(), fresh)
	must.NoErr(t, err)
	migratedSignature, err := sqliteutil.SchemaSignature(context.Background(), db)
	must.NoErr(t, err)
	if !reflect.DeepEqual(freshSignature, migratedSignature) {
		t.Fatalf("fresh and legacy-migrated jobs schemas differ\n--- fresh ---\n%s\n--- migrated ---\n%s", strings.Join(freshSignature, "\n"), strings.Join(migratedSignature, "\n"))
	}
}

// execJobsV2Schema creates a complete current database for tests.
func execJobsV2Schema(db *sql.DB) error {
	return initJobsV2Schema(context.Background(), db)
}
