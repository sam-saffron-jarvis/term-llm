package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func (m *Manager) executeRun(run Run) { m.executeRunContext(context.Background(), run) }

func TestJobsV2CancelRunAfterClaimedToRunningTransition(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "cancel-claimed-race",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")
	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = ?`, RunClaimed, run.ID, RunQueued)), "mark run claimed")

	runnerStarted := make(chan struct{})
	cancelObserved := make(chan struct{})
	releaseRunner := make(chan struct{})
	runnerDone := make(chan struct{})
	defer func() {
		select {
		case <-releaseRunner:
		default:
			close(releaseRunner)
		}
	}()
	mgr.runners[RunnerProgram] = jobsV2RunnerFunc(func(ctx context.Context, job Job, pw ProgressWriter) (RunResult, error) {
		close(runnerStarted)
		<-ctx.Done()
		close(cancelObserved)
		<-releaseRunner
		return RunResult{}, ctx.Err()
	})

	go func() {
		mgr.executeRun(run)
		close(runnerDone)
	}()
	select {
	case <-runnerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not start")
	}

	cancelled, err := mgr.CancelRun(run.ID)
	must.NoErr(t, err, "CancelRun failed")
	if cancelled.Status != RunCancelRequested {
		t.Fatalf("cancelled status = %s, want %s", cancelled.Status, RunCancelRequested)
	}
	select {
	case <-cancelObserved:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not observe cancellation")
	}

	close(releaseRunner)
	select {
	case <-runnerDone:
	case <-time.After(2 * time.Second):
		t.Fatal("runner did not finish")
	}
	finished, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun failed")
	if finished.Status != RunCancelled {
		t.Fatalf("finished status = %s, want %s", finished.Status, RunCancelled)
	}
}

func TestJobsV2CancelRunDoesNotOverrideCompletedRun(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "cancel-completion-race",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")
	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, started_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND status = ?`, RunRunning, time.Now().UTC(), run.ID, RunQueued)), "mark run running")

	cancelCalled := false
	mgr.mu.Lock()
	mgr.cancels[run.ID] = func() { cancelCalled = true }
	mgr.mu.Unlock()

	must.NoErr(t, mgr.finishRun(run.ID, RunSucceeded, RunResult{Stdout: "ok"}, nil, run.Attempt), "finish run")
	completed, err := mgr.CancelRun(run.ID)
	must.NoErr(t, err, "CancelRun failed")
	if completed.Status != RunSucceeded {
		t.Fatalf("completed status = %s, want %s", completed.Status, RunSucceeded)
	}
	if cancelCalled {
		t.Fatal("cancel function called after run completed")
	}
}

func TestJobsV2FinishRunDoesNotOverrideCancelRequested(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:          "cancel-authoritative",
		Enabled:       true,
		RunnerType:    RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
		RetryPolicy:   json.RawMessage(`{"max_attempts":2}`),
	})
	must.NoErr(t, err, "CreateJob failed")
	if job.ID == "" {
		t.Fatal("expected created job to have an id")
	}

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")

	started := time.Now().UTC()
	must.NoErr(t, must.ErrOf(mgr.db.Exec(`UPDATE job_runs_v2 SET status = ?, started_at = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ?`, RunRunning, started, run.ID)), "mark run running")

	cancelled, err := mgr.CancelRun(run.ID)
	must.NoErr(t, err, "CancelRun failed")
	if cancelled.Status != RunCancelRequested {
		t.Fatalf("cancelled status = %s, want %s", cancelled.Status, RunCancelRequested)
	}

	result := RunResult{Response: "partial output", ExitCode: 17}
	must.NoErr(t, mgr.finishRun(run.ID, RunFailed, result, errors.New("runner failed after cancel request"), run.Attempt), "finishRun failed")

	current, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun failed")
	if current.Status != RunCancelled {
		t.Fatalf("run status = %s, want %s", current.Status, RunCancelled)
	}
	if current.ExitReason != exitReasonCancelled {
		t.Fatalf("exit reason = %q, want %q", current.ExitReason, exitReasonCancelled)
	}
	if current.Error != context.Canceled.Error() {
		t.Fatalf("error = %q, want %q", current.Error, context.Canceled.Error())
	}
	if current.Response != result.Response {
		t.Fatalf("response = %q, want %q", current.Response, result.Response)
	}
	if current.FinishedAt == nil {
		t.Fatal("expected cancelled run to have finished_at set")
	}

	var retryRuns int
	must.NoErr(t, mgr.db.QueryRow(`SELECT COUNT(*) FROM job_runs_v2 WHERE job_id = ? AND id != ?`, job.ID, run.ID).Scan(&retryRuns), "count retry runs")
	if retryRuns != 0 {
		t.Fatalf("retry runs = %d, want 0", retryRuns)
	}
}

func TestJobsV2ClaimNextRunSkipsFutureScheduledQueuedRuns(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(Job{
		Name:           "claim-next-run",
		Enabled:        true,
		RunnerType:     RunnerProgram,
		RunnerConfig:   json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:    TriggerManual,
		TriggerConfig:  json.RawMessage(`{}`),
		TimeoutSeconds: 30,
	})
	must.NoErr(t, err, "CreateJob failed")

	now := time.Now().UTC()
	_, err = mgr.db.Exec(`INSERT INTO job_runs_v2 (id, job_id, attempt, trigger, scheduled_for, status, created_at, updated_at) VALUES (?, ?, 1, 'retry', ?, ?, ?, ?)`,
		"run_future", job.ID, now.Add(5*time.Minute), RunQueued, now, now)
	must.NoErr(t, err, "insert future queued run")
	_, err = mgr.db.Exec(`INSERT INTO job_runs_v2 (id, job_id, attempt, trigger, scheduled_for, status, created_at, updated_at) VALUES (?, ?, 1, 'manual', ?, ?, ?, ?)`,
		"run_ready", job.ID, now.Add(-time.Second), RunQueued, now, now)
	must.NoErr(t, err, "insert ready queued run")

	run, ok, err := mgr.claimNextRun()
	must.NoErr(t, err, "claimNextRun failed")
	if !ok {
		t.Fatal("claimNextRun returned no run")
	}
	if run.ID != "run_ready" {
		t.Fatalf("claimed run = %q, want run_ready", run.ID)
	}

	futureRun, err := mgr.GetRun("run_future")
	must.NoErr(t, err, "GetRun failed")
	if futureRun.Status != RunQueued {
		t.Fatalf("future run status = %s, want %s", futureRun.Status, RunQueued)
	}

	_, ok, err = mgr.claimNextRun()
	must.NoErr(t, err, "second claimNextRun failed")
	if ok {
		t.Fatal("claimNextRun should not claim future-scheduled queued runs")
	}
}

func TestJobsV2ExecuteRunRequeuesClaimWhenManagerClosed(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "jobs_v2.db")
	mgr, err := newJobsV2Manager(dbPath, 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() {
		if !mgr.isClosed() {
			_ = mgr.Close()
		}
	}()

	runner := &testJobsV2Runner{}
	mgr.runners[RunnerProgram] = runner
	job, err := mgr.CreateJob(Job{
		Name:           "closed-execute-run",
		Enabled:        true,
		RunnerType:     RunnerProgram,
		RunnerConfig:   json.RawMessage(`{}`),
		TriggerType:    TriggerManual,
		TriggerConfig:  json.RawMessage(`{}`),
		TimeoutSeconds: 30,
	})
	must.NoErr(t, err, "CreateJob failed")
	queued, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")
	claimed, ok, err := mgr.claimNextRun()
	must.NoErr(t, err, "claimNextRun failed")
	if !ok || claimed.ID != queued.ID {
		t.Fatalf("claimNextRun = (%q, %v), want %q true", claimed.ID, ok, queued.ID)
	}

	// Hold CloseContext at its worker wait so executeRun sees shutdown while the
	// database is still open, matching a worker between claim and admission.
	mgr.wg.Add(1)
	workerDone := false
	defer func() {
		if !workerDone {
			mgr.wg.Done()
		}
	}()
	closeErr := make(chan error, 1)
	go func() {
		closeErr <- mgr.CloseContext(context.Background())
	}()
	deadline := time.Now().Add(2 * time.Second)
	for !mgr.isClosed() {
		if time.Now().After(deadline) {
			t.Fatal("manager did not start closing")
		}
		time.Sleep(time.Millisecond)
	}

	mgr.executeRun(claimed)
	mgr.wg.Done()
	workerDone = true
	must.NoErr(t, <-closeErr, "CloseContext failed")
	if runner.called {
		t.Fatal("runner was invoked after manager shutdown")
	}

	reopened, err := newJobsV2Manager(dbPath, 0, nil)
	must.NoErr(t, err, "reopen jobs manager failed")
	defer func() { _ = reopened.Close() }()
	recovered, err := reopened.GetRun(claimed.ID)
	must.NoErr(t, err, "GetRun after reopen failed")
	if recovered.Status != RunQueued {
		t.Fatalf("status after reopen = %s, want %s", recovered.Status, RunQueued)
	}
	if recovered.WorkerID != "" {
		t.Fatalf("worker_id after reopen = %q, want empty", recovered.WorkerID)
	}
	if recovered.StartedAt != nil {
		t.Fatal("started_at was set even though closed manager should not start the run")
	}
	events, _, err := reopened.ListRunEvents(claimed.ID, 0, 100, 0)
	must.NoErr(t, err, "ListRunEvents after reopen failed")
	foundRequeue := false
	for _, event := range events {
		if event.EventType == "requeued" {
			foundRequeue = true
			break
		}
	}
	if !foundRequeue {
		t.Fatalf("run events = %#v, want a requeued event", events)
	}

	reopenedRunner := &testJobsV2Runner{}
	reopened.runners[RunnerProgram] = reopenedRunner
	reclaimed, ok, err := reopened.claimNextRun()
	must.NoErr(t, err, "claimNextRun after reopen failed")
	if !ok || reclaimed.ID != claimed.ID {
		t.Fatalf("claimNextRun after reopen = (%q, %v), want %q true", reclaimed.ID, ok, claimed.ID)
	}
	reopened.executeRun(reclaimed)
	if !reopenedRunner.called {
		t.Fatal("requeued run was not executable after reopen")
	}
	finished, err := reopened.GetRun(claimed.ID)
	must.NoErr(t, err, "GetRun after execution failed")
	if finished.Status != RunSucceeded {
		t.Fatalf("finished status = %s, want %s", finished.Status, RunSucceeded)
	}
}

func TestJobsV2ExecuteRunRetriesFinishRunAfterTransientDBLock(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "jobs_v2.db")
	dsn := dbPath + "?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	must.NoErr(t, err, "sql.Open failed")
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	must.NoErr(t, InitSchema(context.Background(), db), "execJobsV2Schema failed")

	lockReleased := make(chan struct{})
	var runID string
	mgr := &Manager{
		db:       db,
		workerID: "worker_test",
		runners: map[RunnerType]Runner{
			RunnerProgram: jobsV2RunnerFunc(func(ctx context.Context, job Job, pw ProgressWriter) (RunResult, error) {
				lockDB, err := sql.Open("sqlite", dsn)
				if err != nil {
					return RunResult{}, err
				}
				lockDB.SetMaxOpenConns(1)
				lockDB.SetMaxIdleConns(1)
				tx, err := lockDB.Begin()
				if err != nil {
					_ = lockDB.Close()
					return RunResult{}, err
				}
				if _, err := tx.Exec(`INSERT INTO job_run_events_v2 (run_id, event_type, message, created_at) VALUES (?, 'lock', 'transient lock', CURRENT_TIMESTAMP)`, runID); err != nil {
					_ = tx.Rollback()
					_ = lockDB.Close()
					return RunResult{}, err
				}
				go func() {
					time.Sleep(70 * time.Millisecond)
					_ = tx.Rollback()
					_ = lockDB.Close()
					close(lockReleased)
				}()
				return RunResult{Stdout: "ok"}, nil
			}),
		},
		cancels: make(map[string]context.CancelFunc),
	}

	job, err := mgr.CreateJob(Job{
		Name:           "retry-finish-run",
		Enabled:        true,
		RunnerType:     RunnerProgram,
		RunnerConfig:   json.RawMessage(`{}`),
		TriggerType:    TriggerManual,
		TriggerConfig:  json.RawMessage(`{}`),
		TimeoutSeconds: 30,
	})
	must.NoErr(t, err, "CreateJob failed")
	queued, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")
	claimed, ok, err := mgr.claimNextRun()
	must.NoErr(t, err, "claimNextRun failed")
	if !ok || claimed.ID != queued.ID {
		t.Fatalf("claimNextRun = (%q, %v), want %q true", claimed.ID, ok, queued.ID)
	}
	runID = claimed.ID

	mgr.executeRun(claimed)

	select {
	case <-lockReleased:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for transient lock release")
	}
	updated, err := mgr.GetRun(claimed.ID)
	must.NoErr(t, err, "GetRun after executeRun failed")
	if updated.Status != RunSucceeded {
		t.Fatalf("status = %s, want %s", updated.Status, RunSucceeded)
	}
	active, err := mgr.countActiveRuns(job.ID)
	must.NoErr(t, err, "countActiveRuns failed")
	if active != 0 {
		t.Fatalf("active runs = %d, want 0", active)
	}
}
