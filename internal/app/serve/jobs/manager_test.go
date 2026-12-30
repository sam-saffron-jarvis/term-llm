package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	corejobs "github.com/term-llm/term-llm/internal/jobs"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewJobsV2ManagerLimitsFileBackedDBConnections(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "jobs_v2.db")
	mgr, err := newJobsV2Manager(dbPath, 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	if got := mgr.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("MaxOpenConnections = %d, want 1 for file-backed DB", got)
	}
}

func TestNewJobsV2ManagerReconcilesSkippedMisfiresBeforeSchedulerStarts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "jobs_v2.db")
	db, err := sql.Open("sqlite", dbPath)
	must.NoErr(t, err, "sql.Open")
	if err := InitSchema(context.Background(), db); err != nil {
		_ = db.Close()
		t.Fatalf("execJobsV2Schema: %v", err)
	}
	past := time.Now().UTC().Add(-10 * time.Minute)
	_, err = db.Exec(`INSERT INTO jobs_v2 (id, name, enabled, runner_type, runner_config, trigger_type, trigger_config, schedule_timezone, concurrency_policy, max_concurrent_runs, timeout_seconds, misfire_policy, next_run_at, created_at, updated_at) VALUES ('startup_skip', 'startup_skip', 1, ?, '{"command":"true"}', ?, '{"expression":"*/5 * * * *","timezone":"UTC"}', 'UTC', 'forbid', 1, 30, ?, ?, ?, ?)`, RunnerProgram, TriggerCron, MisfireSkip, past, past, past)
	if err != nil {
		_ = db.Close()
		t.Fatalf("insert startup job: %v", err)
	}
	must.NoErr(t, db.Close(), "close seed database")

	startedAt := time.Now().UTC()
	mgr, err := newJobsV2Manager(dbPath, 0, nil)
	must.NoErr(t, err, "newJobsV2Manager")
	defer func() { _ = mgr.Close() }()
	// Give the zero-delay scheduler pass enough time to expose an ordering bug:
	// without synchronous reconciliation it would enqueue the stale run.
	time.Sleep(100 * time.Millisecond)

	job, err := mgr.GetJob("startup_skip")
	must.NoErr(t, err, "GetJob")
	if job.NextRunAt == nil || !job.NextRunAt.After(startedAt) {
		t.Fatalf("next_run_at = %v, want after startup %v", job.NextRunAt, startedAt)
	}
	var runs int
	must.NoErr(t, mgr.db.QueryRow(`SELECT COUNT(*) FROM job_runs_v2 WHERE job_id = 'startup_skip'`).Scan(&runs), "count startup runs")
	if runs != 0 {
		t.Fatalf("startup created %d stale runs, want 0", runs)
	}
}

func timePointer(value time.Time) *time.Time {
	return &value
}

func TestJobsV2RecoverRunsCancelsCancelRequestedRuns(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "recover-cancel-requested",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")

	startedAt := time.Now().UTC().Add(-time.Second)
	_, err = mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, started_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, RunCancelRequested, startedAt, run.ID)
	must.NoErr(t, err, "mark cancel_requested failed")

	must.NoErr(t, mgr.recoverRuns(), "recoverRuns failed")

	recovered, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun failed")
	if recovered.Status != RunCancelled {
		t.Fatalf("status = %s, want %s", recovered.Status, RunCancelled)
	}
	if recovered.FinishedAt == nil {
		t.Fatalf("finished_at was not set for recovered cancelled run")
	}
}

func TestJobsV2RecoverRunsMarksInterruptedRunsFailed(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "recover-interrupted",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")

	claimed, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob claimed failed")
	runningID := "run_" + wire.RandomSuffix()
	queuedID := "run_" + wire.RandomSuffix()
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`INSERT INTO job_runs_v2 (id, job_id, attempt, trigger, scheduled_for, status, created_at, updated_at) VALUES (?, ?, 1, 'manual', CURRENT_TIMESTAMP, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, runningID, job.ID, RunQueued)), "insert running run failed")
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`INSERT INTO job_runs_v2 (id, job_id, attempt, trigger, scheduled_for, status, created_at, updated_at) VALUES (?, ?, 1, 'manual', CURRENT_TIMESTAMP, ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`, queuedID, job.ID, RunQueued)), "insert queued run failed")

	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, response = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, RunClaimed, "partial claimed", claimed.ID)), "mark claimed failed")
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, response = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, RunRunning, "partial running", runningID)), "mark running failed")

	must.NoErr(t, mgr.recoverRuns(), "recoverRuns failed")

	for _, tc := range []struct {
		id       string
		response string
	}{
		{claimed.ID, "partial claimed"},
		{runningID, "partial running"},
	} {
		recovered, err := mgr.GetRun(tc.id)
		if err != nil {
			t.Fatalf("GetRun(%s) failed: %v", tc.id, err)
		}
		if recovered.Status != RunFailed {
			t.Fatalf("run %s status = %s, want %s", tc.id, recovered.Status, RunFailed)
		}
		if recovered.Response != tc.response {
			t.Fatalf("run %s response = %q, want %q", tc.id, recovered.Response, tc.response)
		}
		if recovered.Error != "worker lost before run could finish" {
			t.Fatalf("run %s error = %q", tc.id, recovered.Error)
		}
		if recovered.ExitReason != exitReasonWorkerLost {
			t.Fatalf("run %s exit_reason = %q, want %q", tc.id, recovered.ExitReason, exitReasonWorkerLost)
		}
	}

	stillQueued, err := mgr.GetRun(queuedID)
	must.NoErr(t, err, "GetRun queued failed")
	if stillQueued.Status != RunQueued {
		t.Fatalf("queued status = %s, want %s", stillQueued.Status, RunQueued)
	}
}

func TestJobsV2RecoverRunsReleasesConnectionOnScanError(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "jobs_v2.db"))
	must.NoErr(t, err, "sql.Open")
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	must.NoErr(t, InitSchema(context.Background(), db), "InitSchema")

	must.NoErr(t, must.ErrOf(db.Exec(
		`INSERT INTO jobs_v2 (id, name, enabled, runner_type, runner_config, trigger_type, trigger_config, concurrency_policy, max_concurrent_runs, timeout_seconds, misfire_policy, created_at, updated_at) VALUES ('job1', 'job1', 1, 'program', '{}', 'manual', '{}', 'forbid', 1, 60, 'skip', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
	)), "insert job")
	must.NoErr(t, must.ErrOf(db.Exec(
		`INSERT INTO job_runs_v2 (id, job_id, attempt, trigger, scheduled_for, status, created_at, updated_at) VALUES ('run1', 'job1', 1, 'manual', 'not-a-timestamp', ?, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
		RunRunning,
	)), "insert malformed run")

	err = (&Manager{db: db}).recoverRuns()
	if err == nil || !strings.Contains(err.Error(), "scan interrupted run:") {
		t.Fatalf("recoverRuns() error = %v, want scan interrupted run error", err)
	}
	if inUse := db.Stats().InUse; inUse != 0 {
		t.Fatalf("db.Stats().InUse = %d after recoverRuns, want 0", inUse)
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var count int
	must.NoErr(t, db.QueryRowContext(ctx, `SELECT COUNT(*) FROM job_runs_v2`).Scan(&count), "follow-up query after recoverRuns")
}

func TestJobsV2RecoverRunsSchedulesRetryForInterruptedRun(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "recover-retry",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
		RetryPolicy:   json.RawMessage(`{"max_attempts":2,"initial_delay":"1ms"}`),
	})
	must.NoErr(t, err, "CreateJob failed")

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, RunRunning, run.ID)), "mark running failed")

	must.NoErr(t, mgr.recoverRuns(), "recoverRuns failed")

	recovered, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun failed")
	if recovered.Status != RunFailed {
		t.Fatalf("status = %s, want %s", recovered.Status, RunFailed)
	}

	rows, err := mgr.db.Query(`SELECT attempt, trigger, status FROM job_runs_v2 WHERE job_id = ? AND id <> ?`, job.ID, run.ID)
	must.NoErr(t, err, "query retry runs")
	defer rows.Close()
	var retryCount int
	for rows.Next() {
		var attempt int
		var trigger string
		var status string
		must.NoErr(t, rows.Scan(&attempt, &trigger, &status), "scan retry run")
		retryCount++
		if attempt != 2 || trigger != "retry" || RunStatus(status) != RunQueued {
			t.Fatalf("retry run = attempt %d trigger %q status %s", attempt, trigger, status)
		}
	}
	must.NoErr(t, rows.Err(), "retry rows err")
	if retryCount != 1 {
		t.Fatalf("retry count = %d, want 1", retryCount)
	}
}

func newJobsV2ManagerWithoutLoops(t *testing.T) *Manager {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	must.NoErr(t, err, "sql.Open failed")
	db.SetMaxOpenConns(1)
	if err := InitSchema(context.Background(), db); err != nil {
		_ = db.Close()
		t.Fatalf("execJobsV2Schema failed: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &Manager{
		db:                 db,
		workerID:           "worker_test",
		schedulerIdleDelay: jobsV2SchedulerIdleDelay,
		workerIdleDelay:    jobsV2WorkerIdleDelay,
		cleanupInterval:    0,
		cancels:            make(map[string]context.CancelFunc),
	}
}

type jobsV2RunnerFunc func(ctx context.Context, job Job, pw ProgressWriter) (RunResult, error)

func (fn jobsV2RunnerFunc) Run(ctx context.Context, job Job, pw ProgressWriter) (RunResult, error) {
	return fn(ctx, job, pw)
}

type testJobsV2Runner struct {
	called bool
}

func (r *testJobsV2Runner) Run(ctx context.Context, job Job, pw ProgressWriter) (RunResult, error) {
	r.called = true
	return RunResult{}, nil
}

func TestJobsV2InjectedRunnerAndNotifierDriveExecution(t *testing.T) {
	runnerJobs := make(chan Job, 1)
	notifications := make(chan struct {
		run    Run
		job    Job
		status RunStatus
		result RunResult
	}, 1)
	wantResult := RunResult{
		ExitCode:     7,
		Stdout:       "runner stdout",
		Stderr:       "runner stderr",
		Thinking:     "runner thinking",
		Response:     "runner response",
		SessionID:    "runner-session",
		TurnCount:    2,
		InputTokens:  30,
		OutputTokens: 12,
		ExitReason:   corejobs.ExitReasonNatural,
	}
	runner := jobsV2RunnerFunc(func(_ context.Context, job Job, pw ProgressWriter) (RunResult, error) {
		runnerJobs <- job
		pw("phase", "injected runner", map[string]any{"source": "test"})
		return wantResult, nil
	})
	notify := func(_ context.Context, run Run, job Job, status RunStatus, result RunResult, _ string, _ bool, _ string) error {
		notifications <- struct {
			run    Run
			job    Job
			status RunStatus
			result RunResult
		}{run: run, job: job, status: status, result: result}
		return nil
	}
	mgr, err := NewManager(":memory:", 1, map[RunnerType]Runner{
		RunnerProgram: runner,
	}, notify)
	must.NoErr(t, err, "newJobsV2ManagerWithRunners")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "injected-execution",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"ignored"}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob")
	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob")

	select {
	case calledJob := <-runnerJobs:
		if calledJob.ID != job.ID {
			t.Fatalf("runner job ID = %q, want %q", calledJob.ID, job.ID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("injected runner was not called")
	}

	select {
	case got := <-notifications:
		if got.run.ID != run.ID || got.job.ID != job.ID {
			t.Fatalf("notification run/job = %q/%q, want %q/%q", got.run.ID, got.job.ID, run.ID, job.ID)
		}
		if got.status != RunSucceeded {
			t.Fatalf("notification status = %q, want %q", got.status, RunSucceeded)
		}
		if got.result != wantResult {
			t.Fatalf("notification result = %+v, want %+v", got.result, wantResult)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("injected notifier was not called")
	}

	stored, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun")
	if stored.Status != RunSucceeded || stored.Stdout != wantResult.Stdout || stored.Stderr != wantResult.Stderr || stored.Thinking != wantResult.Thinking || stored.Response != wantResult.Response || stored.SessionID != wantResult.SessionID || stored.TurnCount != wantResult.TurnCount || stored.InputTokens != wantResult.InputTokens || stored.OutputTokens != wantResult.OutputTokens || stored.ExitReason != wantResult.ExitReason {
		t.Fatalf("stored run did not preserve injected result: %+v", stored)
	}
	events, _, err := mgr.ListRunEvents(run.ID, 0, 100, 0)
	must.NoErr(t, err, "ListRunEvents")
	foundPhase := false
	for _, event := range events {
		if event.EventType == "phase" && event.Message == "injected runner" {
			foundPhase = true
		}
	}
	if !foundPhase {
		t.Fatalf("run events missing injected progress event: %#v", events)
	}
}

func TestJobsV2DatabaseHasOneLiveRecoveryOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	first, err := newJobsV2Manager(path, 0, nil)
	must.NoErr(t, err)
	defer first.Close()
	if second, err := newJobsV2Manager(path, 0, nil); err == nil {
		second.Close()
		t.Fatal("second manager could recover a live owner's database")
	}
	must.NoErr(t, first.Close())
	next, err := newJobsV2Manager(path, 0, nil)
	must.NoErr(t, err, "closed owner retained lock")
	defer next.Close()
}
