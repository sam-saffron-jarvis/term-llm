package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/jobs"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const ownerJobsPath = "/chat/admin/jobs"
const ownerJobsToken = "test-owner-token"

func ownerJobsWeb(manager *servejobs.Manager, store session.Store) *serveServer {
	return &serveServer{
		cfg:    serveServerConfig{ui: true, basePath: "/chat", requireAuth: true, token: ownerJobsToken},
		jobsV2: manager, store: store,
	}
}

func requestExtensionJobs(t *testing.T, h http.Handler, query string, status int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, ownerJobsPath+"?"+query, nil)
	r.Header.Set("Authorization", "Bearer "+ownerJobsToken)
	r.AddCookie(&http.Cookie{Name: "browser-cookie", Value: "must-not-forward"})
	w := webtest.Serve(h.ServeHTTP, r)
	if got := w.Header().Get("Cache-Control"); got != "private, no-store" {
		t.Fatalf("query %q: Cache-Control = %q", query, got)
	}
	if w.Code != status || w.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("query %q: status = %d, headers = %v, body = %.400s", query, w.Code, w.Header(), w.Body.String())
	}
	return w
}

func decodeExtensionJobs[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &result), "decode jobs response")
	return result
}

func TestExtensionJobsWebOwnerOnly(t *testing.T) {
	path := ownerJobsPath + "?op=run&id=run_x"
	web := ownerJobsWeb(nil, nil)
	api := ownerJobsWeb(nil, nil)
	api.cfg.ui = false
	for _, tc := range []struct {
		name   string
		host   *serveServer
		method string
		linked bool
		token  string
		status int
	}{
		{"no web route", api, "GET", false, ownerJobsToken, http.StatusNotFound},
		{"unauthenticated", web, "GET", false, "", http.StatusUnauthorized},
		{"linked device even with bearer", web, "GET", true, ownerJobsToken, http.StatusForbidden},
		{"no scheduler mutations", web, "POST", false, ownerJobsToken, http.StatusMethodNotAllowed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(tc.method, path, nil)
			if tc.linked {
				r = linkedPolicyRequest(tc.method, path, "", policyTestPrincipal("test-phone"))
			}
			if tc.token != "" {
				r.Header.Set("Authorization", "Bearer "+tc.token)
			}
			w := webtest.Serve(tc.host.httpHandler().ServeHTTP, r)
			webtest.Status(t, w, tc.status)
			if tc.linked && w.Header().Get("Cache-Control") != "private, no-store" {
				t.Fatal("linked-device denial is cacheable")
			}
			if tc.status == http.StatusMethodNotAllowed && w.Header().Get("Allow") != "GET, HEAD" {
				t.Fatalf("Allow = %q", w.Header().Get("Allow"))
			}
		})
	}
}

func TestExtensionJobsValidationEmptyMissingUnavailable(t *testing.T) {
	mgr := newJobsV2HostManager(t, 0, nil, nil)
	h := ownerJobsWeb(mgr, nil).httpHandler()
	for _, query := range []string{
		"op=events", "op=trigger", "", "op=run", "op=read&id=", "op=read&id=..",
		"op=read&id=run_x%2Fcancel", "op=run&id=x%00", "op=run&id=x%252fy", "op=run&id=x&id=y",
		"op=run&id=" + strings.Repeat("x", 161), "op=runs&job_id=", "op=runs&job_id=+", "op=list&job_id=job_x",
		"op=list&limit=0", "op=list&limit=201", "op=list&limit=", "op=list&offset=-1", "op=list&offset=1.5",
		"op=list&offset=999999999999999999999999", "op=list&offset=0&offset=2", "op=list&op=list",
		"op=run&id=x&server=https%3A%2F%2Fexample.invalid", "op=list&token=provided", "op=list&offset=%ff",
	} {
		requestExtensionJobs(t, h, query, http.StatusBadRequest)
	}
	for _, query := range []string{"op=list", "op=runs", "op=runs&job_id=absent&offset=100"} {
		page := decodeExtensionJobs[struct {
			Items []any
			Total int
		}](t, requestExtensionJobs(t, h, query, http.StatusOK))
		if page.Items == nil || len(page.Items) != 0 || page.Total != 0 {
			t.Fatalf("query %q: expected empty page, got %#v", query, page)
		}
	}
	for _, query := range []string{"op=run&id=absent", "op=read&id=absent"} {
		requestExtensionJobs(t, h, query, http.StatusNotFound)
	}
	for _, server := range []string{"", "http://", "file:///unsafe", "https://user:pass@example.invalid", "http://example.invalid/path?", "https://example.invalid/#"} {
		t.Setenv("TERM_LLM_JOBS_SERVER", server)
		t.Setenv("TERM_LLM_JOBS_TOKEN", "test-secret")
		remote := ownerJobsWeb(nil, nil).httpHandler()
		requestExtensionJobs(t, remote, "op=list", http.StatusServiceUnavailable)
		requestExtensionJobs(t, remote, "op=definition&id=job_x", http.StatusServiceUnavailable)
	}
}

func TestExtensionJobsLocalAndMountedRemoteParity(t *testing.T) {
	const limit = 64 << 10
	const sessionID = "chat.local"
	// Four fields nearly at maximum JSON expansion, plus a Unicode rune across
	// the cut. Large raw runner config and thinking must not consume the budget.
	output := strings.Repeat("<", limit-1) + "🧪" + strings.Repeat("z", 2<<20)
	store := sessiontest.New(t)
	createActiveTestSession(t, store, sessionID, "")
	flushed := make(chan struct{})
	finish := make(chan struct{})
	completed := make(chan jobsV2Run, 1)
	mgr := newJobsV2HostManager(t, 1, map[jobsV2RunnerType]jobsV2Runner{
		jobsV2RunnerLLM: jobsV2HostRunnerFunc(func(ctx context.Context, _ jobsV2Job, pw servejobs.ProgressWriter) (jobsV2RunResult, error) {
			pw("response_flush", "partial report", nil)
			close(flushed)
			select {
			case <-finish:
			case <-ctx.Done():
			}
			return jobsV2RunResult{
				Response: output, Thinking: "private-reasoning" + output, Stdout: output, Stderr: output,
				SessionID: sessionID, ExitCode: 17, ExitReason: jobs.ExitReasonException, Truncated: true,
				TurnCount: 2, InputTokens: 54, OutputTokens: 11,
			}, errors.New(output)
		}),
	}, func(_ context.Context, run jobsV2Run, _ jobsV2Job, _ jobsV2RunStatus, _ jobsV2RunResult, _ string, _ bool, _ string) error {
		completed <- run
		return nil
	})
	program, err := mgr.CreateJob(jobsV2Job{
		Name: "Backup", RunnerType: jobsV2RunnerProgram, TriggerType: servejobs.TriggerOnce,
		RunnerConfig:  json.RawMessage(`{"command":"private-command","env":{"PRIVATE_ENV":"do-not-project"}}`),
		TriggerConfig: json.RawMessage(`{"run_at":"2078-05-06T00:00:00Z","extra":"private-trigger"}`),
	})
	must.NoErr(t, err)
	runnerConfig, err := json.Marshal(map[string]string{
		"AGENT_NAME": "planner", "instructions": "private-instructions" + strings.Repeat("x", 8<<20), "cwd": "/fixture",
	})
	must.NoErr(t, err)
	job, err := mgr.CreateJob(jobsV2Job{
		Name: "Report", Enabled: true, RunnerType: jobsV2RunnerLLM, RunnerConfig: runnerConfig,
		TriggerType: servejobs.TriggerCron, TriggerConfig: json.RawMessage(`{"expression":"0 0 * * *","timezone":"Australia/Sydney"}`),
	})
	must.NoErr(t, err)
	queued, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err)
	waitJobsV2HostCompletion(t, flushed)

	local := ownerJobsWeb(mgr, store).httpHandler()
	// Mount the real v2 read handlers behind a fixture transport to prove parity
	// without using a real scheduler service or browser-supplied credentials.
	var calls atomic.Int32
	backend := ownerJobsWeb(mgr, nil)
	backend.cfg.basePath = "/mounted"
	backend.cfg.token = "backend-token"
	h := backend.httpHandler()
	remoteServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer backend-token" || r.Header.Get("Cookie") != "" || r.URL.Query().Get("view") != "inspector" {
			t.Errorf("unexpected mounted jobs request: %s %s %v", r.Method, r.URL, r.Header)
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(remoteServer.Close)
	t.Setenv("TERM_LLM_JOBS_SERVER", remoteServer.URL+"/mounted/")
	t.Setenv("TERM_LLM_JOBS_TOKEN", " backend-token ")
	remote := ownerJobsWeb(nil, store).httpHandler()
	query := "op=run&id=" + queued.ID
	for _, web := range []http.Handler{local, remote} {
		active := decodeExtensionJobs[servejobs.InspectorRun](t, requestExtensionJobs(t, web, query, http.StatusOK))
		if active.Status != jobsV2RunRunning || active.Response != "partial report" || active.OutputTruncated || active.OutputUnavailable {
			t.Fatalf("running preview = %+v", active)
		}
	}
	close(finish)
	waitJobsV2HostCompletion(t, completed)

	for _, query := range []string{
		"op=list", "op=list&limit=1&offset=1", "op=runs", "op=runs&limit=1&job_id=" + job.ID,
		"op=read&id=" + job.ID, "op=read&id=" + program.ID,
	} {
		left := requestExtensionJobs(t, local, query, http.StatusOK).Body.String()
		right := requestExtensionJobs(t, remote, query, http.StatusOK).Body.String()
		if left != right {
			t.Errorf("query %q differs:\nlocal %.1000s\nremote %.1000s", query, left, right)
		}
		for _, forbidden := range []string{"runner_config", "private-", `"error"`, `"stdout"`, `"response"`, `"stderr"`, `"thinking"`, `"worker_id"`} {
			if strings.Contains(right, forbidden) {
				t.Errorf("query %q leaked %q", query, forbidden)
			}
		}
	}
	if calls.Load() != 7 {
		t.Errorf("got %d mounted requests, want 7 (local must not hit remote)", calls.Load())
	}
	llm := decodeExtensionJobs[servejobs.InspectorJob](t, requestExtensionJobs(t, local, "op=read&id="+job.ID, http.StatusOK))
	if llm.RunnerType != jobsV2RunnerLLM || llm.Agent != "planner" || llm.CronExpression != "0 0 * * *" || llm.Timezone != "Australia/Sydney" || llm.NextRunAt == nil || llm.LastRun == nil || llm.LastRun.Status != servejobs.RunFailed || llm.LastRun.ID != queued.ID {
		t.Fatalf("LLM schedule = %+v", llm)
	}
	once := decodeExtensionJobs[servejobs.InspectorJob](t, requestExtensionJobs(t, local, "op=read&id="+program.ID, http.StatusOK))
	if once.Enabled || once.NextRunAt != nil || once.RunnerType != jobsV2RunnerProgram || once.Agent != "" || once.RunAt != "2078-05-06T00:00:00Z" || once.LastRun != nil {
		t.Fatalf("program schedule = %+v", once)
	}
	page := decodeExtensionJobs[servejobs.InspectorJobsPage](t, requestExtensionJobs(t, local, "op=list&limit=1&offset=1", http.StatusOK))
	if page.Total != 2 || len(page.Items) != 1 || page.Items[0].ID != program.ID {
		t.Fatalf("unexpected paginated schedule list: %+v", page)
	}
	for _, tc := range []struct {
		web         http.Handler
		wantSession string
	}{{local, sessionID}, {remote, ""}} {
		w := requestExtensionJobs(t, tc.web, query, http.StatusOK)
		run := decodeExtensionJobs[servejobs.InspectorRun](t, w)
		if run.SessionID != tc.wantSession || !run.Truncated || !run.OutputTruncated || run.OutputUnavailable || run.Status != servejobs.RunFailed || run.ExitCode == nil || *run.ExitCode != 17 || run.ExitReason != jobs.ExitReasonException || run.InputTokens != 54 || run.OutputTokens != 11 || run.TurnCount != 2 || run.Attempt != 1 || run.StartedAt == nil || run.FinishedAt == nil {
			t.Fatalf("run summary, link or flags differ: %+v, %q, %v, %v", run.InspectorRunSummary, run.SessionID, run.OutputTruncated, run.OutputUnavailable)
		}
		for _, value := range []string{run.Response, run.Stdout, run.Stderr, run.Error} {
			if len(value) != limit-1 || !utf8.ValidString(value) || value != output[:limit-1] {
				t.Fatalf("preview is not a bounded UTF-8 prefix: length %d", len(value))
			}
		}
		if strings.Contains(w.Body.String(), `"thinking"`) || strings.Contains(w.Body.String(), "private-reasoning") {
			t.Fatal("run detailed response leaked thinking")
		}
	}
}

func TestExtensionJobsLegacyOversizedRunUsesSummary(t *testing.T) {
	const id = "run_test"
	t.Setenv("TERM_LLM_JOBS_TOKEN", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v2/runs/"+id || r.Header.Get("Authorization") != "" {
			t.Errorf("bad legacy request: %s %s %v", r.Method, r.URL, r.Header)
		}
		if r.URL.Query().Get("summary") != "true" {
			// Force a streamed response with no Content-Length. A valid prefix
			// is not a record until the full documented envelope fits the budget.
			_, _ = w.Write([]byte(`{"id":"run_test","job_id":"job_test","status":"running","response":"`))
			w.(http.Flusher).Flush()
			_, _ = w.Write([]byte(strings.Repeat("x", 3<<20) + `"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(servejobs.Run{
			ID: id, JobID: "job_test", Status: jobsV2RunRunning,
			Error: strings.Repeat("private legacy summary error", 42<<10), SessionID: "chat-local",
		})
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TERM_LLM_JOBS_SERVER", srv.URL)
	run := decodeExtensionJobs[servejobs.InspectorRun](t, requestExtensionJobs(t, ownerJobsWeb(nil, nil).httpHandler(), "op=run&id="+id, http.StatusOK))
	if run.ID != id || run.Status != jobsV2RunRunning || !run.OutputUnavailable || run.OutputTruncated || run.Truncated || run.Response != "" || run.Error != "" || run.SessionID != "" {
		t.Fatalf("unexpected legacy fallback: %+v", run)
	}
}

func TestExtensionJobsRemoteErrorsAndMembership(t *testing.T) {
	for _, tc := range []struct {
		query, body               string
		backendStatus, wantStatus int
	}{
		{"op=read&id=job_absent", "private record error", 404, 404},
		{"op=run&id=run_absent", "private record error", 404, 404},
		{"op=list", "private record error", 404, 503},
		{"op=runs", "private record error", 502, 503},
		{"op=read&id=job_x", "private record error", 401, 503},
		{"op=read&id=job_x", `{"id":"job_other","runner_type":"llm","trigger_type":"cron"}`, 200, 503},
		{"op=runs&job_id=job_requested", `{"data":[{"id":"run_x","job_id":"job_other","status":"running"}],"total":1}`, 200, 503},
		{"op=run&id=run_x", `{"id":"run_other","job_id":"job_x","status":"running","response":"private other job"}`, 200, 503},
		{"op=list", `{}`, 200, 503},
		{"op=list", `{"data":[],"total":0} false`, 200, 503},
	} {
		t.Run(tc.query+"/"+http.StatusText(tc.backendStatus), func(t *testing.T) {
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.backendStatus)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(backend.Close)
			t.Setenv("TERM_LLM_JOBS_SERVER", backend.URL)
			w := requestExtensionJobs(t, ownerJobsWeb(nil, nil).httpHandler(), tc.query, tc.wantStatus)
			if strings.Contains(w.Body.String(), "private") {
				t.Fatalf("backend error leaked: %s", w.Body.String())
			}
		})
	}
}

func TestExtensionJobsRemoteCannotRedirectCredentials(t *testing.T) {
	redirected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("jobs reader followed backend redirect")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(redirected.Close)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, redirected.URL, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(backend.Close)
	t.Setenv("TERM_LLM_JOBS_SERVER", backend.URL)
	t.Setenv("TERM_LLM_JOBS_TOKEN", "backend-token")
	requestExtensionJobs(t, ownerJobsWeb(nil, nil).httpHandler(), "op=list", http.StatusServiceUnavailable)
}

func TestExtensionJobsSessionLinksRequireExactAddressableLocalID(t *testing.T) {
	store := sessiontest.New(t)
	for _, id := range []string{"valid-local", "legacy/undeliverable", "1"} {
		createActiveTestSession(t, store, id, "")
	}
	s := ownerJobsWeb(nil, store)
	for _, id := range []string{"absent", "legacy/undeliverable", "1", ".."} {
		if got := s.inspectorSessionID(t.Context(), id); got != "" {
			t.Errorf("session id %q should not link, got %q", id, got)
		}
	}
	if got := s.inspectorSessionID(t.Context(), "valid-local"); got != "valid-local" {
		t.Fatalf("valid session did not link: %q", got)
	}
}

func TestExtensionJobsLegacyRemoteProjectsNativeFields(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		parts := strings.Split(r.URL.Path, "/")
		next := time.Date(2078, 5, 6, 0, 0, 0, 0, time.UTC)
		job := servejobs.Job{ID: "job_1", Name: "report", Enabled: false, NextRunAt: &next, RunnerType: jobsV2RunnerLLM, TriggerType: servejobs.TriggerCron,
			RunnerConfig:  json.RawMessage(`{"agent_name":"planner","instructions":"private instructions"}`),
			TriggerConfig: json.RawMessage(`{"expression":"0 0 * * *","timezone":"UTC"}`),
		}
		switch parts[2] {
		case "jobs":
			_ = json.NewEncoder(w).Encode(job)
		case "runs":
			_ = json.NewEncoder(w).Encode(servejobs.Run{ID: "run_1", JobID: job.ID, Status: servejobs.RunFailed, Error: "known error", Thinking: "private thinking"})
		}
	}))
	t.Cleanup(backend.Close)
	t.Setenv("TERM_LLM_JOBS_SERVER", backend.URL)
	h := ownerJobsWeb(nil, nil).httpHandler()
	job := requestExtensionJobs(t, h, "op=read&id="+url.QueryEscape("job_1"), http.StatusOK).Body.String()
	run := requestExtensionJobs(t, h, "op=run&id=run_1", http.StatusOK).Body.String()
	if strings.Contains(job, `"next_run_at"`) || !strings.Contains(job, `"agent":"planner"`) || !strings.Contains(job, `"timezone":"UTC"`) || !strings.Contains(run, `"error":"known error"`) || strings.Contains(job+run, "private") {
		t.Fatalf("legacy projections: %s / %s", job, run)
	}
}

func TestExtensionJobsProgramRunKeepsExecutionTruncationSeparate(t *testing.T) {
	completed := make(chan jobsV2Run, 1)
	mgr := newJobsV2HostManager(t, 1, map[jobsV2RunnerType]jobsV2Runner{
		jobsV2RunnerProgram: jobsV2HostRunnerFunc(func(context.Context, jobsV2Job, servejobs.ProgressWriter) (jobsV2RunResult, error) {
			return jobsV2RunResult{Stdout: "captured output", Stderr: "warning", Truncated: true}, nil
		}),
	}, func(_ context.Context, run jobsV2Run, _ jobsV2Job, _ jobsV2RunStatus, _ jobsV2RunResult, _ string, _ bool, _ string) error {
		completed <- run
		return nil
	})
	job, err := mgr.CreateJob(jobsV2Job{
		Name: "Program", Enabled: true, RunnerType: jobsV2RunnerProgram, TriggerType: servejobs.TriggerManual,
		RunnerConfig: json.RawMessage(`{"command":"fixture-never-started"}`),
	})
	must.NoErr(t, err)
	queued, err := mgr.TriggerJob(job.ID)
	must.NoErr(t, err)
	waitJobsV2HostCompletion(t, completed)
	w := requestExtensionJobs(t, ownerJobsWeb(mgr, nil).httpHandler(), "op=run&id="+queued.ID, http.StatusOK)
	run := decodeExtensionJobs[servejobs.InspectorRun](t, w)
	if run.Status != servejobs.RunSucceeded || !run.Truncated || run.OutputTruncated || run.OutputUnavailable || run.Stdout != "captured output" || run.Stderr != "warning" {
		t.Fatalf("unexpected program detail: %+v", run)
	}
}

func TestExtensionJobsControls(t *testing.T) {
	mgr := newJobsV2HostManager(t, 0, nil, nil)
	j, err := mgr.CreateJob(jobsV2Job{
		Name: "fixture", Enabled: true, RunnerType: jobsV2RunnerProgram, TriggerType: servejobs.TriggerCron,
		RunnerConfig:  json.RawMessage(`{"command":"private-command"}`),
		TriggerConfig: json.RawMessage(`{"expression":"0 0 * * *","timezone":"UTC"}`),
	})
	must.NoErr(t, err)
	local := ownerJobsWeb(mgr, nil).httpHandler()
	backend := httptest.NewServer(local)
	defer backend.Close()
	t.Setenv("TERM_LLM_JOBS_SERVER", "http://127.0.0.1:1")
	split := ownerJobsWeb(nil, nil)
	split.cfg.jobsServer = backend.URL + "/chat/"
	remote := split.httpHandler()
	t.Setenv("TERM_LLM_JOBS_TOKEN", ownerJobsToken)
	t.Setenv("TERM_LLM_JOBS_CONTROL", "")
	send := func(h http.Handler, op string, linked bool, status int) string {
		t.Helper()
		path := ownerJobsPath + "/control"
		body := `{"op":"` + op + `","id":"` + j.ID + `"}`
		r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if linked {
			r = linkedPolicyRequest(http.MethodPost, path, body, policyTestPrincipal("fixture"))
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer "+ownerJobsToken)
		w := webtest.Serve(h.ServeHTTP, r)
		webtest.Status(t, w, status)
		if w.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(w.Body.String(), "private-command") {
			t.Fatal("bad owner response")
		}
		return w.Body.String()
	}
	send(local, "pause", true, 403)
	send(remote, "pause", true, 403)
	send(local, "delete", false, 400)
	requestExtensionJobs(t, remote, "op=definition&id="+j.ID, 200)
	if !decodeExtensionJobs[servejobs.InspectorJob](t, requestExtensionJobs(t, remote, "op=read&id="+j.ID, 200)).CanControl {
		t.Fatal("split host dropped scheduler control eligibility")
	}
	send(remote, "pause", false, 200)
	send(local, "pause", false, 409)
	send(remote, "resume", false, 200)
	send(local, "resume", false, 409)
	if result := send(remote, "run_now", false, 200); !strings.Contains(result, `"run_id":"run_`) {
		t.Fatalf("bad receipt: %s", result)
	}
	t.Setenv("TERM_LLM_JOBS_SERVER", "")
	remote = ownerJobsWeb(nil, nil).httpHandler()
	send(remote, "pause", false, 503)
	var calls atomic.Int32
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "POST" || r.URL.Path != "/mounted/v2/jobs/"+j.ID+"/control" {
			t.Errorf("unexpected control request %s %s", r.Method, r.URL.Path)
		}
		http.Redirect(w, r, "/elsewhere", 307)
	}))
	defer broken.Close()
	t.Setenv("TERM_LLM_JOBS_SERVER", broken.URL+"/mounted")
	send(remote, "run_now", false, 503)
	if calls.Load() != 1 {
		t.Fatal("control replayed")
	}
}

func TestExtensionJobsDefinition(t *testing.T) {
	m := newJobsV2HostManager(t, 0, nil, nil)
	program, err := m.CreateJob(jobsV2Job{
		Name: "report", RunnerType: jobsV2RunnerProgram, TriggerType: servejobs.TriggerManual,
		RunnerConfig: json.RawMessage(`{
   "command":"daily-report", "args":["--date","today","--token","private-value","--password=private-inline"],
   "env":["PRIVATE=private-env"], "cwd":"/reports", "new_field":"private-future"
 }`),
		TimeoutSeconds: 111, Labels: json.RawMessage(`{"label":"private-label"}`),
		RetryPolicy: json.RawMessage(`{"max_attempts":3}`),
	})
	must.NoErr(t, err)
	agent, err := m.CreateJob(jobsV2Job{
		Name: "triage", RunnerType: jobsV2RunnerLLM, TriggerType: servejobs.TriggerManual,
		RunnerConfig: json.RawMessage(`{
   "agent_name":"helper", "instructions":"Summarize token usage. password=private-value",
   "cwd":"/work", "model":"fast", "session_id":"private-session",
   "system_message":"private-system", "notify_origin":{"session_id":"private-origin"}
 }`),
	})
	must.NoErr(t, err)
	local := ownerJobsWeb(m, nil).httpHandler()
	srv := httptest.NewServer(local)
	defer srv.Close()
	t.Setenv("TERM_LLM_JOBS_SERVER", srv.URL+"/chat")
	t.Setenv("TERM_LLM_JOBS_TOKEN", ownerJobsToken)
	t.Setenv("TERM_LLM_JOBS_DEFINITIONS", "")
	remote := ownerJobsWeb(nil, nil).httpHandler()
	linked := linkedPolicyRequest(http.MethodGet, ownerJobsPath+"?op=definition&id="+agent.ID, "", policyTestPrincipal("fixture"))
	linked.Header.Set("Authorization", "Bearer "+ownerJobsToken)
	webtest.Status(t, webtest.Serve(remote.ServeHTTP, linked), http.StatusForbidden)
	for _, h := range []http.Handler{local, remote} {
		for _, q := range []string{"op=list", "op=read&id=" + agent.ID, "op=read&id=" + program.ID} {
			body := requestExtensionJobs(t, h, q, 200).Body.String()
			for _, field := range []string{"instructions", "daily-report", "private-", "runner_config", "/reports"} {
				if strings.Contains(body, field) {
					t.Fatalf("%s exposed %q", q, field)
				}
			}
		}
		requestExtensionJobs(t, h, "op=definition&id=unknown", 404)
		for _, q := range []string{"op=definition", "op=definition&id=a&id=b", "op=definition&id=a&limit=1", "op=definition&id=.."} {
			requestExtensionJobs(t, h, q, 400)
		}
		read := func(id string) servejobs.InspectorDefinition {
			t.Helper()
			w := requestExtensionJobs(t, h, "op=definition&id="+id, 200)
			if strings.Contains(w.Body.String(), "private-") || strings.Contains(w.Body.String(), `"env"`) {
				t.Fatal("definition included unapproved fields")
			}
			return decodeExtensionJobs[servejobs.InspectorDefinition](t, w)
		}
		p := read(program.ID)
		if p.Program == nil || p.LLM != nil || p.Program.Command != "daily-report" || p.Program.Cwd != "/reports" ||
			len(p.Program.Args) != 5 || p.Program.Args[1] != "today" || !p.Redacted || p.Truncated ||
			p.RetryPolicy.MaxAttempts != 3 || p.TimeoutSeconds != 111 {
			t.Fatalf("unexpected program: %+v", p)
		}
		a := read(agent.ID)
		if a.LLM == nil || a.Program != nil || !strings.HasPrefix(a.LLM.Instructions, "Summarize token usage.") || a.LLM.Model != "fast" || !a.Redacted {
			t.Fatalf("unexpected agent definition: %+v", a.LLM)
		}
	}
}

func TestExtensionJobsRemoteEndpointErrors(t *testing.T) {
	// The deprecated settings no longer mask the scheduler's response.
	t.Setenv("TERM_LLM_JOBS_DEFINITIONS", "0")
	t.Setenv("TERM_LLM_JOBS_CONTROL", "0")
	for _, tc := range []struct {
		name, body   string
		status, want int
	}{
		{"missing", `{"error":{"type":"not_found","message":"private"}}`, 404, 404},
		{"old server", "404 page not found\n", 404, 501},
		{"unsupported", "private", 501, 501},
		{"oversized", strings.Repeat("private", 1024), 404, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer backend.Close()
			t.Setenv("TERM_LLM_JOBS_SERVER", backend.URL)
			h := ownerJobsWeb(nil, nil).httpHandler()
			definition := requestExtensionJobs(t, h, "op=definition&id=job_x", tc.want)
			req := httptest.NewRequest(http.MethodPost, ownerJobsPath+"/control", strings.NewReader(`{"id":"job_x","op":"run_now"}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+ownerJobsToken)
			control := webtest.Serve(h.ServeHTTP, req)
			webtest.Status(t, control, tc.want)
			if calls.Load() != 2 || strings.Contains(definition.Body.String()+control.Body.String(), "private") {
				t.Fatal("unexpected replay or backend error disclosure")
			}
		})
	}
}
