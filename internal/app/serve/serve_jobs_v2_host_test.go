package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	progressive "github.com/term-llm/term-llm/internal/app/runtime/progressive"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/jobs"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func newJobsV2Manager(dbPath string, workers int, llmExec servejobs.LLMExecutor) (*jobsV2Manager, error) {
	return newJobsV2ManagerWithNotifier(dbPath, workers, llmExec, nil)
}

func TestJobsV2OnceProgramRunLifecycle(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 1, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}

	runAt := time.Now().Add(-time.Second).UTC().Format(time.RFC3339)
	body := `{
		"name":"once-run",
		"enabled":true,
		"runner_type":"program",
		"runner_config":{"command":"echo","args":["hello-jobs-v2"]},
		"trigger_type":"once",
		"trigger_config":{"run_at":"` + runAt + `"},
		"timeout_seconds":30
	}`

	rr := webtest.Serve(srv.jobsHTTP().Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", body))
	webtest.Status(t, rr, http.StatusCreated, "create")

	var created jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &created), "decode create response")
	if created.ID == "" {
		t.Fatalf("missing job id")
	}

	waitForServeCondition(t, 8*time.Second, func() bool {
		listRR := webtest.Serve(srv.jobsHTTP().Runs, httptest.NewRequest(http.MethodGet, "/v2/runs?job_id="+created.ID, nil))
		webtest.Status(t, listRR, http.StatusOK, "runs")

		var listResp struct {
			Data []jobsV2Run `json:"data"`
		}
		must.NoErr(t, json.Unmarshal(listRR.Body.Bytes(), &listResp), "decode runs list")
		if len(listResp.Data) > 0 {
			run := listResp.Data[0]
			if run.Status == servejobs.RunSucceeded {
				if !strings.Contains(run.Stdout, "hello-jobs-v2") {
					t.Fatalf("stdout = %q, want contains hello-jobs-v2", run.Stdout)
				}
				return true
			}
		}
		return false
	}, "one-off job run to succeed")

	jobRR := webtest.Serve(srv.jobsHTTP().JobByID, httptest.NewRequest(http.MethodGet, "/v2/jobs/"+created.ID, nil))
	webtest.Status(t, jobRR, http.StatusOK, "job get")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(jobRR.Body.Bytes(), &job), "decode job")
	if job.Enabled {
		t.Fatalf("once job should auto-disable after scheduling")
	}
}

func TestJobsV2RunsSummaryOmitsOutputPayload(t *testing.T) {
	payload := strings.Repeat("payload", 1024)
	completions := make(chan jobsV2Run, 1)
	mgr := newJobsV2HostManager(t, 1, map[jobsV2RunnerType]jobsV2Runner{
		jobsV2RunnerProgram: jobsV2HostRunnerFunc(func(context.Context, jobsV2Job, servejobs.ProgressWriter) (jobsV2RunResult, error) {
			return jobsV2RunResult{
				ExitCode:     7,
				Stdout:       payload,
				Stderr:       payload,
				Thinking:     payload,
				Response:     payload,
				ExitReason:   jobs.ExitReasonException,
				Truncated:    true,
				TurnCount:    3,
				InputTokens:  100,
				OutputTokens: 20,
			}, errors.New("sample error")
		}),
	}, func(_ context.Context, run jobsV2Run, _ jobsV2Job, _ jobsV2RunStatus, _ jobsV2RunResult, _ string, _ bool, _ string) error {
		completions <- run
		return nil
	})

	job, err := mgr.CreateJob(jobsV2Job{
		Name:          "summary-payload",
		Enabled:       true,
		RunnerType:    jobsV2RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   servejobs.TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "create job")

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "trigger job")
	completed := waitJobsV2HostCompletion(t, completions)
	if completed.ID != run.ID {
		t.Fatalf("completed run ID = %q, want %q", completed.ID, run.ID)
	}

	srv := &serveServer{jobsV2: mgr}
	listRR := webtest.Serve(srv.jobsHTTP().Runs, httptest.NewRequest(http.MethodGet, "/v2/runs?summary=1&job_id="+job.ID, nil))
	webtest.Status(t, listRR, http.StatusOK, "summary runs")
	var listResp struct {
		Data []jobsV2Run `json:"data"`
	}
	must.NoErr(t, json.Unmarshal(listRR.Body.Bytes(), &listResp), "decode summary runs list")
	if len(listResp.Data) != 1 {
		t.Fatalf("summary runs len = %d, want 1", len(listResp.Data))
	}
	summary := listResp.Data[0]
	if summary.Stdout != "" || summary.Stderr != "" || summary.Thinking != "" || summary.Response != "" {
		t.Fatalf("summary included output payloads: stdout=%d stderr=%d thinking=%d response=%d", len(summary.Stdout), len(summary.Stderr), len(summary.Thinking), len(summary.Response))
	}
	if summary.Error != "sample error" || summary.ExitReason != jobs.ExitReasonException || !summary.Truncated || summary.TurnCount != 3 || summary.InputTokens != 100 || summary.OutputTokens != 20 {
		t.Fatalf("summary lost metadata: %+v", summary)
	}

	summaryDetailRR := webtest.Serve(srv.jobsHTTP().RunByID, httptest.NewRequest(http.MethodGet, "/v2/runs/"+run.ID+"?summary=true", nil))
	webtest.Status(t, summaryDetailRR, http.StatusOK, "summary detail")
	var summaryDetail jobsV2Run
	must.NoErr(t, json.Unmarshal(summaryDetailRR.Body.Bytes(), &summaryDetail), "decode summary detail")
	if summaryDetail.Stdout != "" || summaryDetail.Stderr != "" || summaryDetail.Thinking != "" || summaryDetail.Response != "" {
		t.Fatalf("summary detail included output payloads: stdout=%d stderr=%d thinking=%d response=%d", len(summaryDetail.Stdout), len(summaryDetail.Stderr), len(summaryDetail.Thinking), len(summaryDetail.Response))
	}
	if summaryDetail.Status != servejobs.RunFailed || summaryDetail.Error != "sample error" || summaryDetail.ExitReason != jobs.ExitReasonException {
		t.Fatalf("summary detail lost status metadata: %+v", summaryDetail)
	}

	detailRR := webtest.Serve(srv.jobsHTTP().RunByID, httptest.NewRequest(http.MethodGet, "/v2/runs/"+run.ID, nil))
	webtest.Status(t, detailRR, http.StatusOK, "detail run")
	var detail jobsV2Run
	must.NoErr(t, json.Unmarshal(detailRR.Body.Bytes(), &detail), "decode detail run")
	if detail.Stdout != payload || detail.Stderr != payload || detail.Thinking != payload || detail.Response != payload {
		t.Fatalf("detail run did not preserve full payloads")
	}
}

func TestJobsV2ManualTriggerAndCancel(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 1, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}

	createBody := `{
		"name":"manual-sleep",
		"enabled":true,
		"runner_type":"program",
		"runner_config":{"command":"sleep","args":["5"]},
		"trigger_type":"manual",
		"trigger_config":{},
		"timeout_seconds":30
	}`
	rr := webtest.Serve(srv.jobsHTTP().Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", createBody))
	webtest.Status(t, rr, http.StatusCreated, "create")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")

	triggerRR := webtest.Serve(srv.jobsHTTP().JobByID, httptest.NewRequest(http.MethodPost, "/v2/jobs/"+job.ID+"/trigger", nil))
	webtest.Status(t, triggerRR, http.StatusAccepted, "trigger")
	var run jobsV2Run
	must.NoErr(t, json.Unmarshal(triggerRR.Body.Bytes(), &run), "decode run")

	waitForServeCondition(t, 3*time.Second, func() bool {
		current, err := mgr.GetRun(run.ID)
		return err == nil && (current.Status == jobsV2RunRunning || current.Status == jobsV2RunClaimed)
	}, "run to start")

	cancelRR := webtest.Serve(srv.jobsHTTP().RunByID, httptest.NewRequest(http.MethodPost, "/v2/runs/"+run.ID+"/cancel", nil))
	webtest.Status(t, cancelRR, http.StatusOK, "cancel")

	// Allow generous time for: SIGKILL delivery → process exit → WaitDelay pipe
	// drain → cmd.Output() return → ctx.Err() check → finishRun DB write → poll.
	waitForServeCondition(t, 10*time.Second, func() bool {
		current, err := mgr.GetRun(run.ID)
		return err == nil && current.Status == servejobs.RunCancelled
	}, "run to cancel")
}

func TestJobsV2CreateDefaultsEnabledWhenOmitted(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}
	body := `{
		"name":"default-enabled",
		"runner_type":"program",
		"runner_config":{"command":"echo","args":["hello"]},
		"trigger_type":"manual",
		"trigger_config":{}
	}`

	rr := webtest.Serve(srv.jobsHTTP().Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", body))
	webtest.Status(t, rr, http.StatusCreated, "create")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")
	if !job.Enabled {
		t.Fatalf("created job should default enabled=true when enabled is omitted")
	}
}

func TestJobsV2CreateRespectsExplicitDisabled(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}
	body := `{
		"name":"explicit-disabled",
		"enabled":false,
		"runner_type":"program",
		"runner_config":{"command":"echo","args":["hello"]},
		"trigger_type":"manual",
		"trigger_config":{}
	}`

	rr := webtest.Serve(srv.jobsHTTP().Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", body))
	webtest.Status(t, rr, http.StatusCreated, "create")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")
	if job.Enabled {
		t.Fatalf("created job should respect explicit enabled=false")
	}
}

func TestJobsV2PatchPreservesEnabledWhenOmitted(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}
	created, err := mgr.CreateJob(jobsV2Job{
		Name:          "patch-enabled",
		Enabled:       true,
		RunnerType:    jobsV2RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   servejobs.TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")

	rr := webtest.Serve(srv.jobsHTTP().JobByID, webtest.JSON(http.MethodPatch, "/v2/jobs/"+created.ID, `{"name":"renamed"}`))
	webtest.Status(t, rr, http.StatusOK, "patch")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")
	if !job.Enabled {
		t.Fatalf("patch without enabled should preserve enabled=true")
	}
	if job.Name != "renamed" {
		t.Fatalf("name = %q, want renamed", job.Name)
	}
}

func TestJobsV2PatchRespectsExplicitDisabled(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 0, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}
	created, err := mgr.CreateJob(jobsV2Job{
		Name:          "patch-disable",
		Enabled:       true,
		RunnerType:    jobsV2RunnerProgram,
		RunnerConfig:  json.RawMessage(`{"command":"echo","args":["x"]}`),
		TriggerType:   servejobs.TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob failed")

	rr := webtest.Serve(srv.jobsHTTP().JobByID, webtest.JSON(http.MethodPatch, "/v2/jobs/"+created.ID, `{"enabled":false}`))
	webtest.Status(t, rr, http.StatusOK, "patch")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")
	if job.Enabled {
		t.Fatalf("patch should respect explicit enabled=false")
	}
}

func TestJobsV2RunEventsEndpoint(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 1, nil)
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	srv := &serveServer{jobsV2: mgr}

	createBody := `{
		"name":"events-echo",
		"enabled":true,
		"runner_type":"program",
		"runner_config":{"command":"echo","args":["hello-events"]},
		"trigger_type":"manual",
		"trigger_config":{},
		"timeout_seconds":30
	}`
	rr := webtest.Serve(srv.jobsHTTP().Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", createBody))
	webtest.Status(t, rr, http.StatusCreated, "create")
	var job jobsV2Job
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &job), "decode job")

	triggerRR := webtest.Serve(srv.jobsHTTP().JobByID, httptest.NewRequest(http.MethodPost, "/v2/jobs/"+job.ID+"/trigger", nil))
	webtest.Status(t, triggerRR, http.StatusAccepted, "trigger")
	var run jobsV2Run
	must.NoErr(t, json.Unmarshal(triggerRR.Body.Bytes(), &run), "decode run")

	// The run row becomes terminal before the worker appends the timeline
	// event. Wait for the event the endpoint is about to read.
	waitForServeCondition(t, 5*time.Second, func() bool {
		events, _, err := mgr.ListRunEvents(run.ID, 0, 100, 0)
		if err != nil {
			return false
		}
		for _, event := range events {
			if event.EventType == string(servejobs.RunSucceeded) {
				return true
			}
		}
		return false
	}, "succeeded run event")

	eventsRR := webtest.Serve(srv.jobsHTTP().RunByID, httptest.NewRequest(http.MethodGet, "/v2/runs/"+run.ID+"/events", nil))
	webtest.Status(t, eventsRR, http.StatusOK, "events")
	var eventsResp struct {
		Data []servejobs.RunEvent `json:"data"`
	}
	must.NoErr(t, json.Unmarshal(eventsRR.Body.Bytes(), &eventsResp), "decode events")
	if len(eventsResp.Data) == 0 {
		t.Fatalf("expected run events")
	}

	seen := map[string]bool{}
	for _, ev := range eventsResp.Data {
		seen[ev.EventType] = true
	}
	for _, required := range []string{"queued", "claimed", "running", "succeeded"} {
		if !seen[required] {
			t.Fatalf("expected event type %q in timeline", required)
		}
	}
}

func TestJobsV2LLMProgressiveRunStoresEnvelopeAndProgressEvents(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 1, func(ctx context.Context, cfg servejobs.LLMConfig, onEvent func(core.Event)) (servejobs.LLMExecResult, error) {
		if cfg.AgentName != "planner" {
			t.Fatalf("agent_name = %q, want %q", cfg.AgentName, "planner")
		}
		if strings.TrimSpace(cfg.SessionID) == "" {
			t.Fatal("expected session_id to be set for llm job runs")
		}
		onEvent(core.Event{
			Type: core.EventToolCall,
			Tool: &core.ToolCall{
				ID:        "progress-1",
				Name:      "update_progress",
				Arguments: json.RawMessage(`{"state":{"step":"draft"},"reason":"milestone","message":"draft ready"}`),
			},
		})
		onEvent(core.Event{
			Type:        core.EventToolExecEnd,
			ToolCallID:  "progress-1",
			ToolName:    "update_progress",
			ToolSuccess: true,
		})
		return servejobs.LLMExecResult{
			Progressive: &progressive.RunResult{
				ExitReason: jobs.ExitReasonNatural,
				Finalized:  true,
				Progress: map[string]any{
					"step": "draft",
				},
			},
		}, nil
	})
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(jobsV2Job{
		Name:       "progressive-llm",
		Enabled:    true,
		RunnerType: jobsV2RunnerLLM,
		RunnerConfig: json.RawMessage(`{
			"agent_name":"planner",
			"instructions":"Plan carefully",
			"cwd":".",
			"progressive":true
		}`),
		TriggerType:    servejobs.TriggerManual,
		TriggerConfig:  json.RawMessage(`{}`),
		TimeoutSeconds: 30,
	})
	must.NoErr(t, err, "CreateJob failed")

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")

	waitForServeCondition(t, 5*time.Second, func() bool {
		current, err := mgr.GetRun(run.ID)
		if err == nil && current.Status == servejobs.RunSucceeded {
			run = current
			return true
		}
		return false
	}, "progressive llm run")

	// Response should be the human-readable output from progressiveOutputText.
	// With no FinalResponse or FallbackText, it falls back to JSON-marshaled progress state.
	var progressState map[string]any
	must.NoErr(t, json.Unmarshal([]byte(run.Response), &progressState), "response is not progress JSON")
	if got := progressState["step"]; got != "draft" {
		t.Fatalf("progress step = %#v, want %q", got, "draft")
	}
	if run.ExitReason != jobs.ExitReasonNatural {
		t.Fatalf("exit_reason = %q, want %q", run.ExitReason, jobs.ExitReasonNatural)
	}
	if strings.TrimSpace(run.SessionID) == "" {
		t.Fatal("expected persisted run session_id to be populated")
	}

	events, _, err := mgr.ListRunEvents(run.ID, 0, 100, 0)
	must.NoErr(t, err, "ListRunEvents failed")

	foundProgressUpdate := false
	for _, ev := range events {
		if ev.EventType == "progress_update" {
			foundProgressUpdate = true
			break
		}
	}
	if !foundProgressUpdate {
		t.Fatalf("expected progress_update event, got %+v", events)
	}
}

func TestJobsV2_ProgressiveLLM_FinalResponseProse(t *testing.T) {
	mgr, err := newJobsV2Manager(":memory:", 1, func(ctx context.Context, cfg servejobs.LLMConfig, onEvent func(core.Event)) (servejobs.LLMExecResult, error) {
		return servejobs.LLMExecResult{
			Progressive: &progressive.RunResult{
				ExitReason:    exitReasonTimeout,
				Finalized:     true,
				FinalResponse: "Here are the top 10 sci-fi audiobooks released in the past year.",
				Progress: map[string]any{
					"entries": []string{"Book A", "Book B"},
				},
			},
		}, nil
	})
	must.NoErr(t, err, "newJobsV2Manager failed")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(jobsV2Job{
		Name:       "progressive-prose",
		Enabled:    true,
		RunnerType: jobsV2RunnerLLM,
		RunnerConfig: json.RawMessage(`{
			"agent_name":"planner",
			"instructions":"Find audiobooks",
			"cwd":".",
			"progressive":true
		}`),
		TriggerType:    servejobs.TriggerManual,
		TriggerConfig:  json.RawMessage(`{}`),
		TimeoutSeconds: 30,
	})
	must.NoErr(t, err, "CreateJob failed")

	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob failed")

	waitForServeCondition(t, 5*time.Second, func() bool {
		current, err := mgr.GetRun(run.ID)
		if err == nil && current.Status == servejobs.RunTimedOut {
			run = current
			return true
		}
		return false
	}, "progressive prose run")

	// When FinalResponse is set, Response should be the prose, not JSON.
	expected := "Here are the top 10 sci-fi audiobooks released in the past year."
	if run.Response != expected {
		t.Fatalf("Response = %q, want prose %q", run.Response, expected)
	}
}

func TestJobsV2ManagerWrapperKeepsNilExecutorFailure(t *testing.T) {
	notifications := make(chan struct {
		status  jobsV2RunStatus
		errText string
	}, 1)
	mgr, err := newJobsV2ManagerWithNotifier(":memory:", 1, nil, func(_ context.Context, _ jobsV2Run, _ jobsV2Job, status jobsV2RunStatus, _ jobsV2RunResult, _ string, _ bool, errText string) error {
		notifications <- struct {
			status  jobsV2RunStatus
			errText string
		}{status: status, errText: errText}
		return nil
	})
	must.NoErr(t, err, "newJobsV2ManagerWithNotifier")
	defer func() { _ = mgr.Close() }()

	job, err := mgr.CreateJob(jobsV2Job{
		Name:          "nil-executor",
		Enabled:       true,
		RunnerType:    jobsV2RunnerLLM,
		RunnerConfig:  json.RawMessage(`{"agent_name":"developer","instructions":"work","cwd":"."}`),
		TriggerType:   servejobs.TriggerManual,
		TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err, "CreateJob")
	run, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err, "TriggerJob")

	select {
	case got := <-notifications:
		if got.status != servejobs.RunFailed || got.errText != "llm runner is not configured" {
			t.Fatalf("notification = status %q error %q, want failed nil-executor error", got.status, got.errText)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("nil-executor completion notification was not called")
	}
	stored, err := mgr.GetRun(run.ID)
	must.NoErr(t, err, "GetRun")
	if stored.Status != servejobs.RunFailed || stored.Error != "llm runner is not configured" {
		t.Fatalf("stored run = status %q error %q, want failed nil-executor error", stored.Status, stored.Error)
	}
}
