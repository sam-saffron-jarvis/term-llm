package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/classify"
	"github.com/term-llm/term-llm/internal/classify/backends"
	classifytypesafe "github.com/term-llm/term-llm/internal/classify/typesafe"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

type recordingDecisionLog struct {
	mu   sync.Mutex
	rows []liveclassify.DecisionRecord
}

func (l *recordingDecisionLog) Enqueue(row liveclassify.DecisionRecord) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.rows = append(l.rows, row)
	return true
}

func (l *recordingDecisionLog) last() liveclassify.DecisionRecord {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.rows) == 0 {
		return liveclassify.DecisionRecord{}
	}
	return l.rows[len(l.rows)-1]
}

type liveDecisionClassifierFunc func(context.Context, liveclassify.State) (liveclassify.Decision, error)

func (f liveDecisionClassifierFunc) Classify(ctx context.Context, state liveclassify.State) (liveclassify.Decision, error) {
	return f(ctx, state)
}

type countingLiveStateStore struct {
	session.Store
	mu    sync.Mutex
	gets  int
	lists int
}

func (s *countingLiveStateStore) Get(ctx context.Context, id string) (*session.Session, error) {
	s.mu.Lock()
	s.gets++
	s.mu.Unlock()
	return s.Store.Get(ctx, id)
}

func (s *countingLiveStateStore) List(ctx context.Context, options session.ListOptions) ([]session.SessionSummary, error) {
	s.mu.Lock()
	s.lists++
	s.mu.Unlock()
	return s.Store.List(ctx, options)
}

func (s *countingLiveStateStore) counts() (int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets, s.lists
}

type noOpClassifyClient struct{}

func (noOpClassifyClient) Classify(context.Context, classify.Request) (*classify.Response, error) {
	return nil, nil
}

func (noOpClassifyClient) ListModels(context.Context) (*classify.ModelsResponse, error) {
	return nil, nil
}

func TestPrepareLiveClassifyUsesThreeSecondDefault(t *testing.T) {
	cfg := &config.Config{
		Classify: config.ClassifyConfig{Providers: map[string]config.ClassifyProviderConfig{
			"typesafe": {Type: "typesafe", APIKey: "test", Model: "jev-latest"},
		}},
		Live: classifyLiveConfig(),
	}
	cfg.Live.Classify.LogDecisions = false
	old := newLiveClassifyBackend
	defer func() { newLiveClassifyBackend = old }()
	var captured backends.Connection
	newLiveClassifyBackend = func(options backends.Connection) (classify.Backend, error) {
		captured = options
		return noOpClassifyClient{}, nil
	}
	classifier, store, err := prepareLiveClassify(cfg)
	if err != nil || classifier == nil || store != nil {
		t.Fatalf("prepare = %v, %v, %v", classifier, store, err)
	}
	if captured.Timeout != liveClassifyDefaultTimeout {
		t.Fatalf("timeout = %v, want %v", captured.Timeout, liveClassifyDefaultTimeout)
	}
}

func TestPrepareLiveClassifyClampsConfiguredTimeoutToRoutingBudget(t *testing.T) {
	cfg := &config.Config{
		Classify: config.ClassifyConfig{Providers: map[string]config.ClassifyProviderConfig{
			"typesafe": {Type: "typesafe", APIKey: "test", Model: "jev-latest", TimeoutSeconds: 120},
		}},
		Live: classifyLiveConfig(),
	}
	cfg.Live.Classify.LogDecisions = false
	old := newLiveClassifyBackend
	defer func() { newLiveClassifyBackend = old }()
	var captured backends.Connection
	newLiveClassifyBackend = func(options backends.Connection) (classify.Backend, error) {
		captured = options
		return noOpClassifyClient{}, nil
	}
	if _, _, err := prepareLiveClassify(cfg); err != nil {
		t.Fatal(err)
	}
	if captured.Timeout != liveClassifyMaxTimeout {
		t.Fatalf("timeout = %v, want %v", captured.Timeout, liveClassifyMaxTimeout)
	}
}

func TestPrepareLiveClassifySecuresExistingDiagnosticsDirectory(t *testing.T) {
	dataHome := t.TempDir()
	t.Setenv("XDG_DATA_HOME", dataHome)
	diagnosticsDir := filepath.Join(dataHome, "term-llm", "diagnostics")
	must.NoErr(t, os.MkdirAll(diagnosticsDir, 0o755))
	must.NoErr(t, os.Chmod(diagnosticsDir, 0o755))
	cfg := &config.Config{
		Classify: config.ClassifyConfig{Providers: map[string]config.ClassifyProviderConfig{
			"typesafe": {Type: "typesafe", APIKey: "test", Model: "jev-latest"},
		}},
		Live: classifyLiveConfig(),
	}
	old := newLiveClassifyBackend
	defer func() { newLiveClassifyBackend = old }()
	newLiveClassifyBackend = func(backends.Connection) (classify.Backend, error) { return noOpClassifyClient{}, nil }
	_, store, err := prepareLiveClassify(cfg)
	must.NoErr(t, err)
	if store == nil {
		t.Fatal("decision store is nil")
	}
	must.NoErr(t, store.Close())
	for path, want := range map[string]os.FileMode{
		diagnosticsDir:                           0o700,
		filepath.Join(diagnosticsDir, "live.db"): 0o600,
	} {
		info, err := os.Stat(path)
		must.NoErr(t, err)
		if got := info.Mode().Perm(); got != want {
			t.Fatalf("%s mode = %o, want %o", path, got, want)
		}
	}
}

func TestPrepareLiveClassifyFailsAtStartupAndReloadWithoutResolvableProvider(t *testing.T) {
	for _, phase := range []string{"startup", "reload"} {
		t.Run(phase, func(t *testing.T) {
			cfg := &config.Config{Live: classifyLiveConfig()}
			cfg.Live.Classify.Provider = "missing"
			if _, _, err := prepareLiveClassify(cfg); err == nil || !strings.Contains(err.Error(), `classify provider "missing" is not configured`) {
				t.Fatalf("prepareLiveClassify error = %v", err)
			}
		})
	}
}

func TestStartLiveControllerInstallsClassifyRouter(t *testing.T) {
	srv := newTestServeServer()
	srv.cfgRef = &config.Config{Live: classifyLiveConfig()}
	srv.store = sessiontest.New(t)
	createDirectorySession(t, srv.store, &session.Session{ID: "controller-classify", GeneratedShortTitle: "Controller classify"})
	called := make(chan struct{}, 1)
	srv.liveClassifier = liveDecisionClassifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
		select {
		case called <- struct{}{}:
		default:
		}
		return liveclassify.Decision{Intent: liveclassify.IntentStatus, Probabilities: map[string]float64{liveclassify.IntentStatus: 0.99}}, nil
	})
	provider := &stubLiveSession{events: make(chan live.Event, 8), closed: make(chan struct{})}
	record := newLiveSession("classify-controller", "controller-classify")
	must.NoErr(t, srv.registerLiveSession(record))
	if !srv.startLiveController(record, provider) {
		t.Fatal("controller did not start")
	}
	t.Cleanup(func() { srv.closeLiveSessions(context.Background()) })
	provider.events <- live.Event{Kind: live.EventDelegationCreated, DelegationID: "classify-item", Text: "what is running"}
	select {
	case <-called:
	case <-time.After(time.Second):
		t.Fatal("classify router was not called")
	}
}

func TestLiveClassifyRouterPhaseOneActions(t *testing.T) {
	t.Run("steer", func(t *testing.T) {
		router, _, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSteer, 0.99, 0))
		defer cleanup()
		result, err := router.Route(context.Background(), live.RouteRequest{Input: "fix the parser"})
		if err != nil || result.Handled || result.Input != "fix the parser" {
			t.Fatalf("result = %+v, %v", result, err)
		}
	})

	t.Run("status", func(t *testing.T) {
		router, srv, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentStatus, 0.91, 0))
		defer cleanup()
		createDirectorySession(t, srv.store.(*session.SQLiteStore), &session.Session{ID: "recent-status", GeneratedShortTitle: "Recent work"})
		result, err := router.Route(context.Background(), live.RouteRequest{Input: "what is running?"})
		if err != nil || !result.Handled || !strings.Contains(result.Answer, "Nothing is running") || !strings.Contains(result.Answer, "Recent") {
			t.Fatalf("result = %+v, %v", result, err)
		}
	})

	t.Run("new session", func(t *testing.T) {
		h := newVoiceNewSessionHarness(t, "classify-new")
		h.conversation(t, &session.Session{ID: "classify-new", GeneratedShortTitle: "Source", Agent: ""})
		h.server.cfgRef.Live = classifyLiveConfig()
		classifier, cleanup := testLiveClassifier(t, liveClassifyResponse(liveclassify.IntentNewSession, 0.95, 0), 0, time.Second)
		defer cleanup()
		router := livecontrol.NewClassifyRouter(liveControlHost{h.server, h.record}, classifier, nil)
		result, err := router.Route(context.Background(), live.RouteRequest{Input: "start a new conversation"})
		if err != nil || !result.Handled || !strings.Contains(result.Answer, "Started a new conversation") || h.record.boundSession() == "classify-new" {
			t.Fatalf("result = %+v binding=%q err=%v", result, h.record.boundSession(), err)
		}
	})

	t.Run("switch session", func(t *testing.T) {
		router, _, record, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSwitchSession, 0.93, 0))
		defer cleanup()
		called := 0
		router.Resolver = func() func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error) {
			called++
			return func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error) {
				record.sessionID = "target"
				return livecontrol.SwitchOutcome{Kind: livecontrol.SwitchSucceeded, Answer: "Switched to Target."}, nil
			}
		}
		result, err := router.Route(context.Background(), live.RouteRequest{Input: "switch to target"})
		if err != nil || !result.Handled || result.Answer != "Switched to Target." || called != 1 {
			t.Fatalf("result = %+v called=%d err=%v", result, called, err)
		}
	})

	t.Run("model control", func(t *testing.T) {
		router, _, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentModelControl, 0.93, 0))
		defer cleanup()
		called := 0
		router.ModelResolver = func() func(context.Context, string, live.RouteRequest) (livecontrol.ModelOutcome, error) {
			called++
			return func(context.Context, string, live.RouteRequest) (livecontrol.ModelOutcome, error) {
				return livecontrol.ModelOutcome{Kind: livecontrol.ModelSwitched, Answer: "Switched the chat model to astra (openai)."}, nil
			}
		}
		result, err := router.Route(context.Background(), live.RouteRequest{Input: "switch to astra"})
		if err != nil || !result.Handled || result.Answer != "Switched the chat model to astra (openai)." || called != 1 {
			t.Fatalf("result = %+v called=%d err=%v", result, called, err)
		}
	})
}

func TestLiveClassifyStatusIncludesRunningSessionAndJobs(t *testing.T) {
	store := sessiontest.New(t)
	createDirectorySession(t, store, &session.Session{ID: "status-running", GeneratedShortTitle: "Active voice work"})
	srv := newTestServeServer()
	srv.store = store
	runs := srv.ensureResponseRuns()
	runs.setActiveRun("status-running", "response-running")
	t.Cleanup(func() { runs.clearActiveRun("status-running", "response-running") })

	activeStarted := make(chan struct{})
	releaseActive := make(chan struct{})
	defer close(releaseActive)
	completions := make(chan jobsV2Run, 2)
	jobs := newJobsV2HostManager(t, 1, map[jobsV2RunnerType]jobsV2Runner{
		jobsV2RunnerProgram: jobsV2HostRunnerFunc(func(ctx context.Context, job jobsV2Job, _ servejobs.ProgressWriter) (jobsV2RunResult, error) {
			if job.Name != "active backup" {
				return jobsV2RunResult{}, nil
			}
			close(activeStarted)
			select {
			case <-releaseActive:
				return jobsV2RunResult{}, nil
			case <-ctx.Done():
				return jobsV2RunResult{}, ctx.Err()
			}
		}),
	}, func(_ context.Context, run jobsV2Run, _ jobsV2Job, _ jobsV2RunStatus, _ jobsV2RunResult, _ string, _ bool, _ string) error {
		completions <- run
		return nil
	})
	srv.jobsV2 = jobs
	recentJob, err := jobs.CreateJob(jobsV2Job{
		Name: "recent report", Enabled: true, RunnerType: jobsV2RunnerProgram,
		RunnerConfig: json.RawMessage(`{"command":"true"}`), TriggerType: servejobs.TriggerManual, TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err)
	recentRun, err := jobs.TriggerJob(recentJob.ID)
	must.NoErr(t, err)
	completed := waitJobsV2HostCompletion(t, completions)
	if completed.ID != recentRun.ID {
		t.Fatalf("completed run ID = %q, want %q", completed.ID, recentRun.ID)
	}
	activeJob, err := jobs.CreateJob(jobsV2Job{
		Name: "active backup", Enabled: true, RunnerType: jobsV2RunnerProgram,
		RunnerConfig: json.RawMessage(`{"command":"true"}`), TriggerType: servejobs.TriggerManual, TriggerConfig: json.RawMessage(`{}`),
	})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(jobs.TriggerJob(activeJob.ID)))
	select {
	case <-activeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("active job runner did not start")
	}

	answer, err := srv.liveClassifyStatus(context.Background())
	must.NoErr(t, err)
	for _, want := range []string{"Currently running:", "Active voice work", "active backup", "Recent:", "recent report succeeded"} {
		if !strings.Contains(answer, want) {
			t.Fatalf("status %q missing %q", answer, want)
		}
	}
}

func TestLiveClassifyStatusDegradesToSessionsWhenJobsUnavailable(t *testing.T) {
	store := sessiontest.New(t)
	createDirectorySession(t, store, &session.Session{ID: "status-session-only", GeneratedShortTitle: "Session fallback"})
	jobs := newJobsV2HostManager(t, 0, map[jobsV2RunnerType]jobsV2Runner{}, nil)
	must.NoErr(t, jobs.Close())
	srv := newTestServeServer()
	srv.store = store
	srv.jobsV2 = jobs
	answer, err := srv.liveClassifyStatus(context.Background())
	must.NoErr(t, err, "status failed instead of degrading")
	if !strings.Contains(answer, "Session fallback") {
		t.Fatalf("sessions-only status = %q", answer)
	}
}

func TestLiveStatusSessionLabelNeverSpeaksRawID(t *testing.T) {
	if got := liveStatusSessionLabel(sessionDirectoryEntry{ID: "private-raw-id", Number: 42}); got != "session #42" {
		t.Fatalf("numbered title-less label = %q", got)
	}
	if got := liveStatusSessionLabel(sessionDirectoryEntry{ID: "private-raw-id"}); got != "an untitled session" {
		t.Fatalf("un-numbered title-less label = %q", got)
	}
}

func TestLiveClassifyRouterFailuresPreserveOriginalInput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    string
		delay   time.Duration
		timeout time.Duration
	}{
		{name: "malformed", body: `{not json`},
		{name: "unknown label", body: liveClassifyResponse("mystery", 0.99, 0)},
		{name: "timeout", body: liveClassifyResponse(liveclassify.IntentStatus, 0.99, 0), delay: 100 * time.Millisecond, timeout: 10 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			router, _, _, cleanup := newLiveClassifyRouterHarnessWithDelay(t, tc.body, tc.delay, tc.timeout)
			defer cleanup()
			const original = "keep every original word"
			result, err := router.Route(context.Background(), live.RouteRequest{Input: original})
			if err != nil || result.Handled || result.Input != original {
				t.Fatalf("result = %+v, %v", result, err)
			}
		})
	}
}

func TestLiveClassifyRouterSlowDecisionWriterNeverBlocksRouting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	decisions, err := liveclassify.OpenDecisionStore(path)
	must.NoErr(t, err)
	locker, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	must.NoErr(t, err)
	defer locker.Close()
	must.NoErr(t, must.ErrOf(locker.Exec("BEGIN IMMEDIATE")))
	router, _, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSteer, 0.99, 0))
	defer cleanup()
	router.Decisions = decisions
	for _, input := range []string{"preserve this exact first request", "and this later request too"} {
		started := time.Now()
		result, routeErr := router.Route(context.Background(), live.RouteRequest{Input: input})
		if routeErr != nil || result.Handled || result.Input != input {
			t.Fatalf("result = %+v, err = %v", result, routeErr)
		}
		if elapsed := time.Since(started); elapsed > 250*time.Millisecond {
			t.Fatalf("Route blocked on decision writer for %v", elapsed)
		}
	}
	must.NoErr(t, must.ErrOf(locker.Exec("ROLLBACK")))
	must.NoErr(t, decisions.Close())
}

func TestLiveClassifyRouterDecisionInsertFailureLeavesResultUntouched(t *testing.T) {
	path := filepath.Join(t.TempDir(), "live.db")
	decisions, err := liveclassify.OpenDecisionStore(path)
	must.NoErr(t, err)
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(db.Exec("DROP TABLE route_decisions")))
	_ = db.Close()
	router, _, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSteer, 0.99, 0))
	defer cleanup()
	router.Decisions = decisions
	const original = "return this unchanged despite the logging failure"
	result, routeErr := router.Route(context.Background(), live.RouteRequest{Input: original})
	if routeErr != nil || result.Handled || result.Input != original {
		t.Fatalf("result = %+v, err = %v", result, routeErr)
	}
	must.NoErr(t, decisions.Close())
}

func TestLiveClassifyRouterLogStateFalseStoresOnlyErrorCategories(t *testing.T) {
	const (
		messageMarker    = "PRIVATE_MESSAGE_MARKER"
		transcriptMarker = "PRIVATE_TRANSCRIPT_MARKER"
		titleMarker      = "PRIVATE_TITLE_MARKER"
		errorMarker      = "PRIVATE_PROVIDER_ERROR_MARKER"
	)
	cases := []struct {
		name       string
		classifier livecontrol.Classifier
		resolver   func() func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error)
		want       string
	}{
		{
			name: "provider error",
			classifier: liveDecisionClassifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
				return liveclassify.Decision{}, errors.New(errorMarker)
			}),
			want: livecontrol.DecisionErrorProvider,
		},
		{
			name: "invalid answer",
			classifier: liveDecisionClassifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
				return liveclassify.Decision{}, fmt.Errorf("%w: %s", liveclassify.ErrInvalidAnswer, errorMarker)
			}),
			want: livecontrol.DecisionErrorClassifyInvalid,
		},
		{
			name: "resolver error",
			classifier: liveDecisionClassifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
				return liveclassify.Decision{Intent: liveclassify.IntentSwitchSession, Probabilities: map[string]float64{liveclassify.IntentSwitchSession: 0.99}}, nil
			}),
			resolver: func() func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error) {
				return func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error) {
					return livecontrol.SwitchOutcome{Kind: livecontrol.SwitchError}, errors.New(errorMarker)
				}
			},
			want: livecontrol.DecisionErrorResolver,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			router, srv, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSteer, 0.99, 0))
			defer cleanup()
			srv.cfgRef.Live.Classify.LogState = false
			current, err := srv.store.Get(context.Background(), "source")
			must.NoErr(t, err)
			current.GeneratedShortTitle = titleMarker
			must.NoErr(t, srv.store.Update(context.Background(), current))
			decisionsPath := filepath.Join(t.TempDir(), "live.db")
			decisions, err := liveclassify.OpenDecisionStore(decisionsPath)
			must.NoErr(t, err)
			router.Decisions = decisions
			router.Classifier = tc.classifier
			if tc.resolver != nil {
				router.Resolver = tc.resolver
			}
			result, err := router.Route(context.Background(), live.RouteRequest{Input: messageMarker, TranscriptDelta: transcriptMarker})
			if err != nil || result.Handled || result.Input != messageMarker {
				t.Fatalf("result = %+v, err = %v", result, err)
			}
			must.NoErr(t, decisions.Close())
			reader, err := liveclassify.OpenDecisionStoreReadOnly(decisionsPath)
			must.NoErr(t, err)
			defer reader.Close()
			stored, err := reader.List(context.Background(), time.Time{}, 10)
			if err != nil || len(stored) != 1 {
				t.Fatalf("stored rows = %+v, err = %v", stored, err)
			}
			row := stored[0]
			if len(row.StateJSON) != 0 || row.Error != tc.want {
				t.Fatalf("row = %+v", row)
			}
			encoded, _ := json.Marshal(row)
			for _, marker := range []string{messageMarker, transcriptMarker, titleMarker, errorMarker} {
				if strings.Contains(string(encoded), marker) {
					t.Fatalf("stored row leaked %q: %s", marker, encoded)
				}
			}
		})
	}
}

func TestLiveClassifyRouterLengthSkipAvoidsSessionStore(t *testing.T) {
	router, srv, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentStatus, 0.99, 0))
	defer cleanup()
	counting := &countingLiveStateStore{Store: srv.store}
	srv.store = counting
	rows := &recordingDecisionLog{}
	router.Decisions = rows
	called := false
	router.Classifier = liveDecisionClassifierFunc(func(context.Context, liveclassify.State) (liveclassify.Decision, error) {
		called = true
		return liveclassify.Decision{}, nil
	})
	words := make([]string, livecontrol.ClassifyMaxWords+1)
	for i := range words {
		words[i] = "word"
	}
	input := strings.Join(words, " ")
	result, err := router.Route(context.Background(), live.RouteRequest{Input: input})
	if err != nil || result.Input != input || result.Handled || called {
		t.Fatalf("result = %+v called=%v err=%v", result, called, err)
	}
	if gets, lists := counting.counts(); gets != 0 || lists != 0 {
		t.Fatalf("session store reads = get:%d list:%d", gets, lists)
	}
	if row := rows.last(); row.ResolverOutcome != "skipped_length" {
		t.Fatalf("decision row = %+v", row)
	}
}

func TestLiveClassifyRouterNewSessionFailureFailsOpenOriginalInput(t *testing.T) {
	router, srv, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentNewSession, 0.99, 0))
	defer cleanup()
	must.NoErr(t, srv.store.Close())
	const original = "start a fresh conversation"
	result, err := router.Route(context.Background(), live.RouteRequest{Input: original})
	if err != nil || result.Handled || result.Input != original {
		t.Fatalf("result = %+v, err = %v", result, err)
	}
}

func TestLiveClassifyRouterLogsDecisionsAndHonoursLogState(t *testing.T) {
	router, srv, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(liveclassify.IntentSteer, 0.99, 0))
	defer cleanup()
	logRows := &recordingDecisionLog{}
	router.Decisions = logRows
	result, err := router.Route(context.Background(), live.RouteRequest{Input: "fix the parser"})
	if err != nil || result.Handled || result.Input != "fix the parser" {
		t.Fatalf("result=%+v err=%v", result, err)
	}
	row := logRows.last()
	if row.GatedLabel != liveclassify.IntentSteer || row.ActedLabel != liveclassify.IntentSteer || len(row.StateJSON) == 0 {
		t.Fatalf("decision row = %+v", row)
	}
	srv.cfgRef.Live.Classify.LogState = false
	must.NoErr(t, must.ErrOf(router.Route(context.Background(), live.RouteRequest{Input: "fix it again"})))
	if row := logRows.last(); len(row.StateJSON) != 0 || len(row.Probabilities) == 0 {
		t.Fatalf("log_state=false row = %+v", row)
	}
}

func TestLiveClassifyRouterMixedNavigationFailsOpenWholeRequest(t *testing.T) {
	for _, label := range []string{liveclassify.IntentNewSession, liveclassify.IntentSwitchSession, liveclassify.IntentModelControl} {
		router, _, _, cleanup := newLiveClassifyRouterHarness(t, liveClassifyResponse(label, 0.99, 0.8))
		const original = "in the album chat make the ornaments smaller"
		result, err := router.Route(context.Background(), live.RouteRequest{Input: original})
		cleanup()
		if err != nil || result.Handled || result.Input != original {
			t.Fatalf("%s result = %+v, %v", label, result, err)
		}
	}
}

func newLiveClassifyRouterHarness(t *testing.T, body string) (*livecontrol.ClassifyRouter, *serveServer, *liveSession, func()) {
	return newLiveClassifyRouterHarnessWithDelay(t, body, 0, time.Second)
}

func newLiveClassifyRouterHarnessWithDelay(t *testing.T, body string, delay, timeout time.Duration) (*livecontrol.ClassifyRouter, *serveServer, *liveSession, func()) {
	t.Helper()
	if timeout == 0 {
		timeout = time.Second
	}
	classifier, closeHTTP := testLiveClassifier(t, body, delay, timeout)
	store := sessiontest.New(t)
	createDirectorySession(t, store, &session.Session{ID: "source", GeneratedShortTitle: "Source"})
	srv := newTestServeServer()
	srv.store = store
	srv.cfgRef = &config.Config{Live: classifyLiveConfig()}
	record := newLiveSession("live-classify", "source")
	must.NoErr(t, srv.registerLiveSession(record))
	return livecontrol.NewClassifyRouter(liveControlHost{srv, record}, classifier, nil), srv, record, closeHTTP
}

func classifyLiveConfig() config.LiveConfig {
	return config.LiveConfig{
		ControlPlane: config.LiveControlPlaneClassify,
		Classify: config.LiveClassifyConfig{
			LogDecisions: true, LogState: true,
			MinConfidence: config.LiveClassifyMinConfidence{Status: 0.6, NewSession: 0.7, SwitchSession: 0.7, SteerNow: 0.8, Side: 0.85},
		},
	}
}

func testLiveClassifier(t *testing.T, body string, delay, timeout time.Duration) (*liveclassify.Classifier, func()) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if delay > 0 {
			time.Sleep(delay)
		}
		_, _ = w.Write([]byte(body))
	}))
	client, err := classifytypesafe.NewClient(classifytypesafe.Options{APIKey: "test", BaseURL: server.URL, Timeout: timeout})
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	return &liveclassify.Classifier{Client: client, Model: "jev-latest"}, server.Close
}

func liveClassifyResponse(label string, confidence, also float64) string {
	probabilities := map[string]float64{
		liveclassify.IntentSteer: 0.01, liveclassify.IntentStatus: 0.01, liveclassify.IntentNewSession: 0.01,
		liveclassify.IntentSwitchSession: 0.01, liveclassify.IntentModelControl: 0.01, liveclassify.IntentSteerNow: 0.01, liveclassify.IntentSide: 0.01,
	}
	if _, ok := probabilities[label]; ok {
		probabilities[label] = confidence
	}
	body, _ := json.Marshal(map[string]any{
		"model": "jev-latest",
		"answers": map[string]any{
			liveclassify.IntentQuestionID:          map[string]any{"type": "choice", "choice": label, "probabilities": probabilities},
			liveclassify.AlsoRequestQuestionID:     map[string]any{"type": "noul", "noul": also},
			liveclassify.UnambiguousStopQuestionID: map[string]any{"type": "noul", "noul": 0.1},
		},
	})
	return string(body)
}

func TestLiveClassifyRouterModelResolverEndToEndAndIsolation(t *testing.T) {
	h := liveModelHarness(t)
	h.server.cfgRef.Live = classifyLiveConfig()
	h.server.cfgRef.Providers["chatgpt"] = config.ProviderConfig{
		Type: "chatgpt", APIKey: "sk-test", Model: "astra", Models: []string{"astra"}, AllowedModels: []string{"astra"},
	}
	h.server.providerCreds.Detect = func(name string) bool { return name == "openai" || name == "chatgpt" }

	// Model-only authority must deny all session mutation and settings tools.
	modelCtx := h.server.withLiveModelAuthority(t.Context(), h.record, "model-test")
	for name, tool := range map[string]core.Tool{
		tools.SessionDirectoryToolName:  &tools.SessionDirectoryTool{},
		tools.LiveSwitchSessionToolName: &tools.LiveSwitchSessionTool{},
		tools.LiveNewSessionToolName:    &tools.LiveNewSessionTool{},
		tools.LiveSettingsToolName:      &tools.LiveSettingsTool{},
	} {
		if _, err := tool.Execute(modelCtx, controlAuthorityProbeArgs(name, "model-test")); !isPermissionDenied(err) {
			t.Fatalf("%s unexpectedly allowed under model-only authority: %v", name, err)
		}
	}

	classifier, closeHTTP := testLiveClassifier(t, liveClassifyResponse(liveclassify.IntentModelControl, 0.96, 0), 0, time.Second)
	defer closeHTTP()
	h.server.liveClassifier = classifier
	agent := mockprovider.NewMockProvider("model-resolver")
	h.server.liveControlProviderFactory = func(string) (core.Provider, error) { return agent, nil }
	router := h.server.newLiveClassifyRouter(h.record)

	// 1. Ambiguous bare spoken name stops after 1 attempt with no speculative switch.
	agent.
		AddToolCall("sw1", livecontrol.SwitchModelToolName, map[string]any{"target": "astra"}).
		AddToolCall("sw2", livecontrol.SwitchModelToolName, map[string]any{"target": "chatgpt:astra"}).
		AddTextResponse("Switched to ChatGPT!")
	res, err := router.Route(t.Context(), live.RouteRequest{Input: "Can you swap to Astra?"})
	must.NoErr(t, err)
	if !res.Handled || strings.Contains(strings.ToLower(res.Answer), "switched") || !strings.Contains(res.Answer, "Multiple models matched") || len(agent.RecordedRequests()) != 1 {
		t.Fatalf("ambiguous route = %+v, requests=%d", res, len(agent.RecordedRequests()))
	}
	sess, err := h.store.Get(t.Context(), "model-test")
	must.NoErr(t, err)
	if sess.Model != "sol" {
		t.Fatalf("ambiguous request mutated model to %q", sess.Model)
	}

	// 2. Follow-up choosing explicit provider:model succeeds and updates persisted model.
	agent = mockprovider.NewMockProvider("model-resolver-2")
	agent.AddToolCall("sw3", livecontrol.SwitchModelToolName, map[string]any{"target": "openai:astra"})
	res, err = router.Route(t.Context(), live.RouteRequest{
		Input:           "use the openai one",
		TranscriptDelta: "assistant: " + res.Answer,
	})
	must.NoErr(t, err)
	if !res.Handled || !strings.Contains(res.Answer, "Switched the chat model to astra (openai)") {
		t.Fatalf("followup switch route = %+v", res)
	}
	sess, err = h.store.Get(t.Context(), "model-test")
	must.NoErr(t, err)
	if sess.Model != "astra" {
		t.Fatalf("followup switch persisted model = %q, want astra", sess.Model)
	}

	// 3. Asking only the current model replies concisely without dumping choices.
	agent = mockprovider.NewMockProvider("model-resolver-3")
	agent.AddToolCall("ls", livecontrol.ListModelsToolName, map[string]any{"current_only": true}).AddTextResponse("You are using astra on openai.")
	res, err = router.Route(t.Context(), live.RouteRequest{Input: "which model are we using?"})
	must.NoErr(t, err)
	if !res.Handled || res.Answer != "Current model: astra (openai) at default effort." {
		t.Fatalf("current model route = %+v", res)
	}
}
