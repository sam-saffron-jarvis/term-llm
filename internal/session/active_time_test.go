package session

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/sqliteutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestActiveTimeMigrationV76(t *testing.T) {
	open := func(name string) *sql.DB {
		t.Helper()
		db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), name))
		must.NoErr(t, err)
		t.Cleanup(func() { _ = db.Close() })
		db.SetMaxOpenConns(1)
		must.NoErr(t, initSchema(db))
		return db
	}
	fresh, upgraded := open("fresh.db"), open("upgrade.db")
	// Synthetic v75 fixture: reverse the additive changes and set the same
	// marker and table shapes used by the immediate predecessor.
	_, err := upgraded.Exec(`ALTER TABLE sessions DROP COLUMN active_ms;
 ALTER TABLE sessions DROP COLUMN active_turns;
 ALTER TABLE sessions DROP COLUMN turn_started_at;
 ALTER TABLE sessions DROP COLUMN turn_active_base_ms;
 ALTER TABLE sessions DROP COLUMN turn_active_fence;
 ALTER TABLE sessions DROP COLUMN has_active_time;
 DROP INDEX serve_response_lifecycle_running_timed;
 ALTER TABLE serve_response_lifecycle DROP COLUMN active_ms;
 ALTER TABLE serve_response_lifecycle DROP COLUMN active_seq;
 UPDATE schema_version SET version=75;
 INSERT INTO sessions(id, name, summary, provider, model, created_at, updated_at)
 VALUES('legacy','preserved','','mock','mock',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP);
 INSERT INTO serve_response_lifecycle(response_id, session_id, run_epoch, state, owner_instance_id, fencing_token, lease_expires_at, started_at, updated_at)
 VALUES('legacy_run','legacy',1,'running','legacy_owner',1,0,123,456);`)
	must.NoErr(t, err)
	ro, err := NewSQLiteStore(Config{Path: sqliteFilePath(t, upgraded), ReadOnly: true})
	must.NoErr(t, err)
	t.Cleanup(func() { _ = ro.Close() })
	row, err := ro.Get(t.Context(), "legacy")
	if err != nil || row == nil || row.HasActiveTime || row.TurnStartedAt != nil {
		t.Fatalf("legacy read-only: %+v, %v", row, err)
	}
	must.NoErr(t, must.ErrOf(ro.List(t.Context(), ListOptions{})))
	_, err = upgraded.Exec(`CREATE TRIGGER fail_v76 BEFORE UPDATE ON schema_version BEGIN SELECT RAISE(ABORT,'injected v76 marker failure'); END`)
	must.NoErr(t, err)
	if err := initSchema(upgraded); err == nil || !strings.Contains(err.Error(), "injected v76 marker failure") {
		t.Fatalf("migration error = %v", err)
	}
	var version int
	if err := upgraded.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 75 {
		t.Fatalf("rollback marker = %d: %v", version, err)
	}
	if exists, err := sqliteutil.ColumnExists(upgraded, "serve_response_lifecycle", "active_seq"); err != nil || exists {
		t.Fatalf("partial migration: column exists=%v, err=%v", exists, err)
	}
	must.NoErr(t, must.ErrOf(upgraded.Exec(`DROP TRIGGER fail_v76`)))
	must.NoErr(t, initSchema(upgraded))
	var active *int64
	var state, owner string
	var seq, updatedAt int64
	if err := upgraded.QueryRow(`SELECT state,owner_instance_id,updated_at,active_ms,active_seq FROM serve_response_lifecycle WHERE response_id='legacy_run'`).Scan(&state, &owner, &updatedAt, &active, &seq); err != nil || state != "running" || owner != "legacy_owner" || updatedAt != 456 || active != nil || seq != 0 {
		t.Fatalf("migration changed running row: %s, %s, %d, %v, %d; %v", state, owner, updatedAt, active, seq, err)
	}
	want, err := sqliteutil.SchemaSignature(t.Context(), fresh)
	must.NoErr(t, err)
	got, err := sqliteutil.SchemaSignature(t.Context(), upgraded)
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("fresh and upgraded schema differ: %v", err)
	}
}

func TestActiveTimeMigrationV77RecoversPreReleaseV76Run(t *testing.T) {
	s, ctx, id := newFileAttentionTestStore(t)
	lease, err := s.AdmitResponseRun(ctx, ResponseRunAdmission{
		Timed: true, StartsTurn: true, ResponseID: "stranded", SessionID: id, OwnerInstanceID: "old-owner",
	})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(s.RenewTimedResponseRunLease(ctx, "stranded", "old-owner", lease.FencingToken, &ResponseRunActiveCheckpoint{ActiveMs: 300, ActiveSeq: 5})))
	// Synthetic pre-release v76 fixture: the timing columns and checkpoint
	// exist, but the turn fence is absent although the marker was committed.
	must.NoErr(t, must.ErrOf(s.db.Exec(`ALTER TABLE sessions DROP COLUMN turn_active_fence;
 UPDATE schema_version SET version=76;
 UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id='stranded';
 CREATE TRIGGER fail_v77 BEFORE UPDATE ON schema_version BEGIN SELECT RAISE(ABORT,'injected v77 marker failure'); END;`)))
	ro, err := NewSQLiteStore(Config{Path: sqliteFilePath(t, s.db), ReadOnly: true})
	must.NoErr(t, err)
	defer ro.Close()
	if row, err := ro.Get(ctx, id); err != nil || row == nil || row.TurnActiveFence != 0 || row.TurnStartedAt == nil || row.RunningTimedFence != lease.FencingToken {
		t.Fatalf("read-only v76 Get: %+v: %v", row, err)
	}
	if rows, err := ro.List(ctx, ListOptions{IDs: []string{id}}); err != nil || len(rows) != 1 || rows[0].TurnActiveFence != 0 || rows[0].RunningTimedFence != lease.FencingToken {
		t.Fatalf("read-only v76 List: %+v: %v", rows, err)
	}
	if err := initSchema(s.db); err == nil || !strings.Contains(err.Error(), "injected v77 marker failure") {
		t.Fatalf("migration error = %v", err)
	}
	var version int
	if err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != 76 {
		t.Fatalf("rollback marker = %d: %v", version, err)
	}
	if exists, err := sqliteutil.ColumnExists(s.db, "sessions", "turn_active_fence"); err != nil || exists {
		t.Fatalf("partial migration: column exists=%v, err=%v", exists, err)
	}
	must.NoErr(t, must.ErrOf(s.db.Exec(`DROP TRIGGER fail_v77`)))
	must.NoErr(t, initSchema(s.db))
	if err := s.db.QueryRow(`SELECT version FROM schema_version`).Scan(&version); err != nil || version != schemaVersion {
		t.Fatalf("upgraded marker = %d: %v", version, err)
	}
	for _, want := range []int{1, 0} {
		if recovered, err := s.RecoverExpiredResponseRuns(ctx, 10); err != nil || len(recovered) != want {
			t.Fatalf("recovered %d runs, want %d: %v", len(recovered), want, err)
		}
	}
	var state string
	var fence int64
	if err := s.db.QueryRow(`SELECT state,fencing_token FROM serve_response_lifecycle WHERE response_id='stranded'`).Scan(&state, &fence); err != nil || state != "orphaned" || fence != lease.FencingToken {
		t.Fatalf("recovered lifecycle = %q/%d: %v", state, fence, err)
	}
	row, err := s.Get(ctx, id)
	if err != nil || row == nil || row.ActiveMs != 300 || row.ActiveTurns != 1 || !row.HasActiveTime {
		t.Fatalf("recovered session = %+v: %v", row, err)
	}
}

func sqliteFilePath(t *testing.T, db *sql.DB) string {
	t.Helper()
	var seq int
	var schema, path string
	must.NoErr(t, db.QueryRow(`PRAGMA database_list`).Scan(&seq, &schema, &path))
	return path
}

func TestActiveTimeAdmissionFinalizeAndSessionRoundTrip(t *testing.T) {
	s, ctx, id := newAttentionTestStore(t)
	start := time.UnixMilli(1700000001234)
	run := func(idRun string, timed, turn bool, ms int64) {
		t.Helper()
		lease, err := s.AdmitResponseRun(ctx, ResponseRunAdmission{Timed: timed, StartsTurn: turn, ResponseID: idRun, SessionID: id, OwnerInstanceID: "owner", StartedAt: start})
		must.NoErr(t, err)
		var value *int64
		var seq int
		if err := s.db.QueryRow(`SELECT active_ms,active_seq FROM serve_response_lifecycle WHERE response_id=?`, idRun).Scan(&value, &seq); err != nil || (value != nil) != timed || value != nil && *value != 0 || seq != 0 {
			t.Fatalf("admission timing %v/%d, err=%v", value, seq, err)
		}
		terminal := ResponseRunTerminal{ResponseID: idRun, OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, Active: &ResponseRunActiveCheckpoint{ActiveMs: ms, ActiveSeq: 5}}
		for range 2 {
			must.NoErr(t, must.ErrOf(s.FinalizeResponseRun(ctx, terminal)))
		}
	}
	run("auto", true, false, 200)
	run("human", true, true, 300)
	run("tui", false, true, 999)
	row, err := s.Get(ctx, id)
	if err != nil || row == nil {
		t.Fatalf("get: %v", err)
	}
	if !row.HasActiveTime || row.ActiveMs != 500 || row.ActiveTurns != 1 || row.TurnStartedAt == nil || *row.TurnStartedAt != start.UnixMilli() || row.TurnActiveBaseMs != 200 {
		t.Fatalf("wrong timing: %+v", row)
	}
	row.Name = "before branch"
	row.ActiveMs = 9 // Persistence must not write stale snapshot timing fields.
	row.ActiveTurns = 0
	row.HasActiveTime = false
	must.NoErr(t, s.Update(ctx, row))
	summaries, err := s.List(ctx, ListOptions{IDs: []string{id}})
	if err != nil || len(summaries) != 1 {
		t.Fatalf("list: %+v %v", summaries, err)
	}
	item := summaries[0]
	if item.Name != "before branch" || !item.HasActiveTime || item.ActiveMs != 500 || item.ActiveTurns != 1 || item.TurnStartedAt == nil || *item.TurnStartedAt != start.UnixMilli() || item.TurnActiveBaseMs != 200 {
		t.Fatalf("wrong summary: %+v", item)
	}
	branch, err := s.CreateBranch(ctx, id, CreateBranchOptions{})
	must.NoErr(t, err)
	if b := branch.Session; b.ActiveMs != 0 || b.ActiveTurns != 0 || b.TurnStartedAt != nil || b.TurnActiveBaseMs != 0 || b.HasActiveTime {
		t.Fatalf("branch inherited timing: %+v", b)
	}
}

func TestActiveTimeRenewalAndOrphanRecovery(t *testing.T) {
	for _, samples := range [][]ResponseRunActiveCheckpoint{{{ActiveMs: 100, ActiveSeq: 1}, {ActiveMs: 300, ActiveSeq: 3}}, {{ActiveMs: 300, ActiveSeq: 3}, {ActiveMs: 100, ActiveSeq: 1}}, nil} {
		t.Run(fmt.Sprint(samples), func(t *testing.T) {
			s, ctx, id := newAttentionTestStore(t)
			lease, err := s.AdmitResponseRun(ctx, ResponseRunAdmission{Timed: true, ResponseID: "run", SessionID: id, OwnerInstanceID: "owner"})
			must.NoErr(t, err)
			for _, sample := range samples {
				// Make renewal visible even though the clock need not tick between calls.
				must.NoErr(t, must.ErrOf(s.db.Exec(`UPDATE serve_response_lifecycle SET lease_expires_at=lease_expires_at-1000 WHERE response_id='run'`)))
				newLease, err := s.RenewTimedResponseRunLease(ctx, "run", "owner", lease.FencingToken, &sample)
				if err != nil || !newLease.LeaseExpiresAt.After(lease.LeaseExpiresAt.Add(-time.Second)) {
					t.Fatalf("renew: %+v, %v", newLease, err)
				}
				lease = newLease
			}
			must.NoErr(t, must.ErrOf(s.db.Exec(`UPDATE serve_response_lifecycle SET lease_expires_at=0,updated_at=9999999999999 WHERE response_id='run'`)))
			for range 2 {
				must.NoErr(t, must.ErrOf(s.RecoverExpiredResponseRuns(ctx, 10)))
			}
			if _, err := s.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "run", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted}); !errors.Is(err, ErrResponseRunLeaseLost) {
				t.Fatalf("orphan did not fence finalizer: %v", err)
			}
			row, err := s.Get(ctx, id)
			want := int64(300)
			if len(samples) == 0 {
				want = 0
			}
			if err != nil || row == nil || !row.HasActiveTime || row.ActiveMs != want || row.ActiveTurns != 0 {
				t.Fatalf("recovered: %+v %v, want %d", row, err, want)
			}
		})
	}
}

func TestActiveTimeFinalizeRacesOrphanRecovery(t *testing.T) {
	s, ctx, id := newFileAttentionTestStore(t)
	lease, err := s.AdmitResponseRun(ctx, ResponseRunAdmission{Timed: true, ResponseID: "race", SessionID: id, OwnerInstanceID: "owner"})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(s.RenewTimedResponseRunLease(ctx, "race", "owner", lease.FencingToken, &ResponseRunActiveCheckpoint{ActiveMs: 100, ActiveSeq: 1})))
	must.NoErr(t, must.ErrOf(s.db.Exec(`UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id='race'`)))
	start := make(chan struct{})
	finalized := make(chan error, 1)
	recovered := make(chan error, 1)
	go func() {
		<-start
		_, err := s.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "race", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, Active: &ResponseRunActiveCheckpoint{ActiveMs: 200, ActiveSeq: 2}})
		finalized <- err
	}()
	go func() { <-start; _, err := s.RecoverExpiredResponseRuns(ctx, 10); recovered <- err }()
	close(start)
	must.NoErr(t, <-recovered)
	err = <-finalized
	want := int64(200)
	if errors.Is(err, ErrResponseRunLeaseLost) {
		want = 100
	} else if err != nil {
		t.Fatal(err)
	}
	row, err := s.Get(ctx, id)
	if err != nil || row == nil || row.ActiveMs != want {
		t.Fatalf("race credit: %+v %v, want %d", row, err, want)
	}
}

func TestActiveTimeLateCreditPreservesNewTurn(t *testing.T) {
	for _, tc := range []struct {
		name   string
		orphan bool
		offset time.Duration
	}{
		{"orphan recovery", true, time.Second},
		{"late finalize", false, time.Second},
		{"same-millisecond recovery", true, 0},
		{"same-millisecond finalize", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ctx, id := newAttentionTestStore(t)
			started := time.UnixMilli(1700000000000)
			admit := func(response, owner string, start time.Time) ResponseRunLease {
				t.Helper()
				lease, err := s.AdmitResponseRun(ctx, ResponseRunAdmission{Timed: true, StartsTurn: true, ResponseID: response, SessionID: id, OwnerInstanceID: owner, StartedAt: start})
				must.NoErr(t, err)
				return lease
			}
			first := admit("old", "owner-a", started)
			must.NoErr(t, must.ErrOf(s.RenewTimedResponseRunLease(ctx, "old", "owner-a", first.FencingToken, &ResponseRunActiveCheckpoint{ActiveMs: 200, ActiveSeq: 1})))
			must.NoErr(t, must.ErrOf(s.db.Exec(`UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id='old'`)))
			secondStart := started.Add(tc.offset)
			second := admit("new", "owner-b", secondStart)
			finalize := func(response, owner string, lease ResponseRunLease, ms int64) {
				t.Helper()
				must.NoErr(t, must.ErrOf(s.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: response, OwnerInstanceID: owner, FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, Active: &ResponseRunActiveCheckpoint{ActiveMs: ms, ActiveSeq: 2}})))
			}
			finalize("new", "owner-b", second, 500)
			if tc.orphan {
				must.NoErr(t, must.ErrOf(s.RecoverExpiredResponseRuns(ctx, 10)))
			} else {
				finalize("old", "owner-a", first, 200)
			}
			row, err := s.Get(ctx, id)
			if err != nil || row == nil || row.ActiveMs != 700 || row.TurnActiveBaseMs != 200 || row.ActiveTurns != 2 || row.TurnStartedAt == nil || *row.TurnStartedAt != secondStart.UnixMilli() {
				t.Fatalf("late credit changed new-turn work: %+v (%v)", row, err)
			}
		})
	}
}
