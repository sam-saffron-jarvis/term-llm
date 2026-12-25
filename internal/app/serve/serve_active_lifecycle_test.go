package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func waitActiveRunSettled(t *testing.T, run *responseRun) {
	t.Helper()
	select {
	case <-run.settled:
	case <-time.After(3 * time.Second):
		t.Fatal("response did not settle")
	}
}

func assertActiveTurn(t *testing.T, s session.Store, sid string, total, start int64) {
	t.Helper()
	row, err := s.Get(t.Context(), sid)
	if err != nil || row == nil || !row.HasActiveTime || row.ActiveMs != total || row.ActiveTurns != 1 || row.TurnStartedAt == nil || *row.TurnStartedAt != start || row.TurnActiveBaseMs != 0 {
		t.Fatalf("session timing = %+v, %v; want total %d and unchanged turn %d", row, err, total, start)
	}
}

type activeClockProvider struct {
	core.Provider
	clock *fakeActiveClock
}

func (p activeClockProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.clock.advance(2 * time.Second)
	return p.Provider.Stream(ctx, req)
}

func TestResponseActiveWakeAddsTimeNotTurn(t *testing.T) {
	provider := mockprovider.NewMockProvider("debug").AddTextResponse("initial result").AddTextResponse("wake result")
	clock := newFakeActiveClock()
	srv, store, rt := newAgentWakeFixtureWithProvider(t, activeClockProvider{Provider: provider, clock: clock})
	started := clock.now().UnixMilli()
	srv.responseActiveNow = clock.now
	srv.shutdownCh = make(chan struct{})
	run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("first")}, core.Request{SessionID: "wake-parent", Model: "fast"}, "wake-parent", startResponseRunOptions{uiSession: true, startsActiveTurn: true, notificationTurn: &session.NotificationTurnAdmission{Human: true}})
	must.NoErr(t, err)
	waitActiveRunSettled(t, run)
	assertActiveTurn(t, store, "wake-parent", 2000, started)
	clock.advance(time.Hour) // Idle time must not affect the turn or total.
	putWakeRun(t, store, "completed")
	srv.wakeAgentParent("wake-parent")
	srv.agentWakeWG.Wait()
	assertActiveTurn(t, store, "wake-parent", 4000, started)
}

func TestResponseActiveWebReloadSuccessor(t *testing.T) {
	for _, mode := range []string{"clean", "old continuation", "failed restore"} {
		t.Run(mode, func(t *testing.T) {
			store := sessiontest.New(t)
			clock := newFakeActiveClock()
			started := clock.now().UnixMilli()
			srv := newWebReloadTestServer(t)
			srv.store = store
			srv.shutdownCh = make(chan struct{})
			srv.responseActiveNow = clock.now
			srv.responseLifecycleOnce.Do(func() {})
			factory := srv.runtimeFactory
			srv.runtimeFactory = func(ctx context.Context, r serveRuntimeRequest) (*serveRuntime, error) {
				rt, err := factory(ctx, r)
				if err == nil {
					rt.provider = activeClockProvider{Provider: rt.provider, clock: clock}
					rt.engine = engine.NewEngine(rt.provider, rt.engine.Tools())
				}
				return rt, err
			}
			saved := webReloadFixture(t, "resp_timed", "mock")
			createActiveTestSession(t, store, saved.View.SessionID, "")
			owner := "original-owner"
			lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{Timed: true, StartsTurn: true, ResponseID: saved.View.Id, SessionID: saved.View.SessionID, RunEpoch: saved.View.RunEpoch, OwnerInstanceID: owner, StartedAt: clock.now()})
			must.NoErr(t, err)
			must.NoErr(t, must.ErrOf(store.RenewTimedResponseRunLease(t.Context(), saved.View.Id, owner, lease.FencingToken, &session.ResponseRunActiveCheckpoint{ActiveMs: 1000, ActiveSeq: 3})))
			saved.View.OwnerInstanceID = owner
			saved.View.FencingToken = lease.FencingToken
			saved.Active = &webRunActive{Timed: true, ActiveMs: 5000, ActiveSeq: 5}
			want, status := int64(7000), "completed"
			switch mode {
			case "old continuation":
				saved.Active = nil
				want = 3000
			case "failed restore":
				saved.Provider = "missing"
				want, status = 1000, "failed"
			}
			clock.advance(time.Hour) // time between the old sample and the new process
			srv.restoreWebRuns(webReloadState{Owner: owner, Runs: []webRunContinuation{saved}})
			run, found := srv.responseRuns.get(saved.View.Id)
			if !found {
				t.Fatal("response identity did not survive reload")
			}
			if mode != "failed restore" {
				waitActiveRunSettled(t, run)
			}
			assertReloadEventIdentity(t, run, saved, "response."+status)
			assertActiveTurn(t, store, saved.View.SessionID, want, started)
			// An additional expiry/recovery pass or a retry of the old fence cannot credit again.
			if mode == "failed restore" {
				attention, err := store.GetAttention(t.Context(), saved.View.SessionID)
				if err != nil || attention.Outcome != session.ResponseRunFailed || attention.ResponseID != saved.View.Id {
					t.Fatalf("failed restore did not finalize as failed: %+v, %v", attention, err)
				}
				if _, err := store.RenewResponseRunLease(t.Context(), saved.View.Id, owner, lease.FencingToken); !errors.Is(err, session.ErrResponseRunLeaseLost) {
					t.Fatalf("finalized lease remained renewable: %v", err)
				}
			}
			must.NoErr(t, must.ErrOf(store.RecoverExpiredResponseRuns(t.Context(), 100)))
			assertActiveTurn(t, store, saved.View.SessionID, want, started)
		})
	}
}

func TestResponseActiveMainSkillStartsTurn(t *testing.T) {
	setup, root := serveSkillTestSetup(t)
	store := sessiontest.New(t)
	const id = "skill-session"
	must.NoErr(t, store.Create(t.Context(), &session.Session{ID: id, CWD: root, Provider: "mock", Model: "mock-model"}))
	clock := newFakeActiveClock()
	started := clock.now().UnixMilli()
	provider := activeClockProvider{Provider: mockprovider.NewMockProvider("mock").AddTextResponse("completed"), clock: clock}
	rt := &serveRuntime{provider: provider, providerKey: "mock", engine: engine.NewEngine(provider, nil), defaultModel: "mock-model", store: store}
	mgr := newServeSessionManager(time.Minute, 4, func(context.Context) (*serveRuntime, error) { return rt, nil })
	defer mgr.Close()
	srv := &serveServer{store: store, sessionMgr: mgr, skillsSetup: setup, shutdownCh: make(chan struct{}), responseActiveNow: clock.now}
	srv.responseLifecycleOnce.Do(func() {})
	defer srv.ensureResponseRuns().Close()
	req := webtest.JSON(http.MethodPost, "/v1/sessions/"+id+"/skills/invoke", `{"name":"default","client_message_id":"timed-skill"}`)
	req.Header.Set("session_id", id)
	recorder := webtest.Serve(srv.handleSessionByID, req)
	var response struct {
		ResponseID string `json:"response_id"`
	}
	if recorder.Code != http.StatusAccepted || json.Unmarshal(recorder.Body.Bytes(), &response) != nil {
		t.Fatalf("skill admission: %d %s", recorder.Code, recorder.Body)
	}
	run, ok := srv.responseRuns.get(response.ResponseID)
	if !ok {
		t.Fatal("no skill response")
	}
	waitActiveRunSettled(t, run)
	assertActiveTurn(t, store, id, 2000, started)
}

// An ordinary first-party message is not a branch, so it takes the general
// streaming path. It is still the user starting a turn.
func TestResponseActiveUIMessageStartsTurn(t *testing.T) {
	ctx := context.Background()
	srv, store := newServeProjectTestServer(t)
	srv.projectsEnabled = false
	srv.cfgRef = &config.Config{DefaultProvider: "mock"}
	srv.shutdownCh = make(chan struct{})
	srv.responseLifecycleOnce.Do(func() {})
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("new answer")
	rt := &serveRuntime{provider: provider, providerKey: "mock", defaultModel: "mock-model", engine: engine.NewEngine(provider, nil), store: store}
	sess := &session.Session{ID: session.NewID(), Provider: "mock", ProviderKey: "mock", Model: "mock-model", Mode: session.ModeChat}
	must.NoErr(t, store.Create(ctx, sess))
	for _, msg := range []core.Message{core.UserText("old question"), core.AssistantText("old answer")} {
		must.NoErr(t, store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, -1)))
	}
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	ticket, err := ProcessSessionInputs().Acquire(ctx, store, sess.ID, InputBinding("", ""))
	must.NoErr(t, err)
	rt.inputs.Store(ticket.Finish(SessionInputSelection{}))
	manager := newServeSessionManager(time.Minute, 10, nil)
	t.Cleanup(manager.Close)
	srv.sessionMgr = manager
	putTestSession(manager, sess.ID, rt)
	t.Cleanup(func() { srv.ensureResponseRuns().Close() })
	body := fmt.Sprintf(`{"input":"new question","client_message_id":"new-turn","previous_response_id":%q,"stream":true}`, srv.latestDurableResponseIDForSession(ctx, sess.ID))
	req := webtest.JSON(http.MethodPost, "/v1/responses", body)
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	req.Header.Set("session_id", sess.ID)
	rr := webtest.Serve(srv.handleResponses, req)
	run, ok := srv.responseRuns.get(rr.Header().Get("x-response-id"))
	if !ok {
		t.Fatalf("no admitted response: %d %s", rr.Code, rr.Body.String())
	}
	waitActiveRunSettled(t, run)
	row, err := store.Get(ctx, sess.ID)
	if err != nil || row == nil || !row.HasActiveTime || row.ActiveTurns != 1 || row.TurnStartedAt == nil {
		t.Fatalf("user message did not start a timed turn: %+v, %v", row, err)
	}
}

// Embed only the original non-renewal methods, not the phase 2 timing API.
type legacyLifecycleMethods interface {
	AdmitResponseRun(context.Context, session.ResponseRunAdmission) (session.ResponseRunLease, error)
	ValidateResponseRunLease(context.Context, string, string, int64) error
	CheckpointResponseRun(context.Context, session.ResponseRunCheckpoint) error
	FinalizeResponseRun(context.Context, session.ResponseRunTerminal) (session.AttentionState, error)
	RecoverExpiredResponseRuns(context.Context, int) ([]session.AttentionState, error)
	ForeignTurnOwner(context.Context, string, string) (string, error)
}
type legacyLifecycleStore struct {
	session.Store
	legacyLifecycleMethods
	sqlite    *session.SQLiteStore
	renewed   chan string
	finalized chan session.ResponseRunTerminal
}

func (s *legacyLifecycleStore) RenewResponseRunLease(ctx context.Context, id, owner string, fence int64) (session.ResponseRunLease, error) {
	lease, err := s.sqlite.RenewResponseRunLease(ctx, id, owner, fence)
	if err == nil {
		s.renewed <- id
	}
	return lease, err
}
func (s *legacyLifecycleStore) FinalizeResponseRun(ctx context.Context, v session.ResponseRunTerminal) (session.AttentionState, error) {
	a, err := s.sqlite.FinalizeResponseRun(ctx, v)
	if err == nil {
		s.finalized <- v
	}
	return a, err
}

func TestResponseActiveLegacyLifecycleStoreStillFencesRuns(t *testing.T) {
	mock := mockprovider.NewMockProvider("debug").AddTextResponse("completed")
	provider := newGatedFirstTurnProvider(mock)
	srv, sqlite, rt := newAgentWakeFixtureWithProvider(t, provider)
	legacy := &legacyLifecycleStore{Store: sqlite, legacyLifecycleMethods: sqlite, sqlite: sqlite, renewed: make(chan string, 1), finalized: make(chan session.ResponseRunTerminal, 1)}
	srv.store = legacy
	srv.shutdownCh = make(chan struct{})
	lifecycle, ok := session.AsServeResponseLifecycleStore(srv.store)
	if !ok {
		t.Fatal("store implementing the original lifecycle API lost lifecycle support")
	}
	run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("first")}, core.Request{SessionID: "wake-parent", Model: "fast"}, "wake-parent", startResponseRunOptions{uiSession: true, startsActiveTurn: true})
	must.NoErr(t, err)
	select {
	case <-provider.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("response did not start")
	}
	must.NoErr(t, sqlite.ValidateResponseRunLease(t.Context(), run.id, srv.responseOwnerID(), run.fencingToken), "response didn't get a durable fence")
	srv.sweepAndRenewResponseLifecycle(t.Context(), lifecycle, srv.responseOwnerID())
	select {
	case id := <-legacy.renewed:
		if id != run.id {
			t.Fatalf("renewed %s instead of %s", id, run.id)
		}
	default:
		t.Fatal("legacy renewal was not called")
	}
	close(provider.release)
	waitActiveRunSettled(t, run)
	select {
	case terminal := <-legacy.finalized:
		if terminal.ResponseID != run.id || terminal.FencingToken != run.fencingToken || terminal.Active != nil || terminal.Outcome != session.ResponseRunCompleted {
			t.Fatalf("legacy terminal = %+v", terminal)
		}
	default:
		t.Fatal("fenced finalization not called")
	}
	row, err := sqlite.Get(t.Context(), run.sessionID)
	if err != nil || row == nil || row.HasActiveTime || row.ActiveTurns != 0 {
		t.Fatalf("legacy row was timed: %+v %v", row, err)
	}
}

func TestResponseActiveRestoreCheckpointsBeforeProviderWork(t *testing.T) {
	for _, tc := range []struct {
		name     string
		timed    bool
		savedSeq int64
		want     int64
	}{{"newer handoff", true, 5, 5000}, {"older handoff", true, 2, 1000}, {"untimed row", false, 5, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			store := sessiontest.New(t)
			srv := newWebReloadTestServer(t)
			srv.store = store
			srv.shutdownCh = make(chan struct{})
			srv.responseLifecycleOnce.Do(func() {})
			provider := newGatedFirstTurnProvider(mockprovider.NewMockProvider("mock").AddTextResponse("completed"))
			srv.runtimeFactory = func(context.Context, serveRuntimeRequest) (*serveRuntime, error) {
				return &serveRuntime{provider: provider, providerKey: "mock", engine: engine.NewEngine(provider, nil), defaultModel: "mock-model"}, nil
			}
			saved := webReloadFixture(t, "resp_check_handoff", "mock")
			createActiveTestSession(t, store, saved.View.SessionID, "")
			const owner = "original-owner"
			lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{Timed: tc.timed, ResponseID: saved.View.Id, SessionID: saved.View.SessionID, RunEpoch: saved.View.RunEpoch, OwnerInstanceID: owner})
			must.NoErr(t, err)
			must.NoErr(t, must.ErrOf(store.RenewTimedResponseRunLease(t.Context(), saved.View.Id, owner, lease.FencingToken, &session.ResponseRunActiveCheckpoint{ActiveMs: 1000, ActiveSeq: 3})))
			saved.View.OwnerInstanceID = owner
			saved.View.FencingToken = lease.FencingToken
			saved.Active = &webRunActive{Timed: true, ActiveMs: 5000, ActiveSeq: tc.savedSeq}
			srv.restoreWebRuns(webReloadState{Owner: owner, Runs: []webRunContinuation{saved}})
			select {
			case <-provider.entered:
			case <-time.After(3 * time.Second):
				t.Fatal("restored provider did not start")
			}
			persisted, err := store.RenewResponseRunLease(t.Context(), saved.View.Id, owner, lease.FencingToken)
			close(provider.release)
			must.NoErr(t, err)
			if active := persisted.Active; (active != nil) != tc.timed || active != nil && active.ActiveMs != tc.want {
				t.Fatalf("checkpoint before first provider work = %+v, want %d/timed=%v", active, tc.want, tc.timed)
			}
		})
	}
}

func TestResponseActiveFailedRestoreSettlesWithoutSweepingIncomingRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "restore.db")
	store := sessiontest.Open(t, path)
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	t.Cleanup(func() { _ = db.Close() })
	srv := newWebReloadTestServer(t)
	srv.store = store
	srv.shutdownCh = make(chan struct{})
	t.Cleanup(func() {
		if srv.responseLifecycleCancel != nil {
			srv.responseLifecycleCancel()
			srv.responseLifecycleWG.Wait()
		}
	})
	const owner = "handoff-owner"
	bad, good := webReloadFixture(t, "resp_timing_failed", "missing"), webReloadFixture(t, "resp_timing_restored", "mock")
	for _, saved := range []*webRunContinuation{&bad, &good} {
		createActiveTestSession(t, store, saved.View.SessionID, "")
		lease, err := store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{Timed: true, StartsTurn: true, Turn: &session.NotificationTurnAdmission{Human: true}, ResponseID: saved.View.Id, SessionID: saved.View.SessionID, RunEpoch: saved.View.RunEpoch, OwnerInstanceID: owner})
		must.NoErr(t, err)
		saved.View.OwnerInstanceID, saved.View.FencingToken = owner, lease.FencingToken
		saved.Active = &webRunActive{Timed: true, ActiveMs: 5000, ActiveSeq: 5}
	}
	bad.Ledger.MaxRev = 19
	bad.Ledger.OutputKeys = map[string]struct{}{"first": {}, "second": {}}
	must.NoErr(t, must.ErrOf(store.RenewTimedResponseRunLease(t.Context(), bad.View.Id, owner, bad.View.FencingToken, &session.ResponseRunActiveCheckpoint{ActiveMs: 1000, ActiveSeq: 3})))
	createActiveTestSession(t, store, "unrelated", "")
	must.NoErr(t, must.ErrOf(store.AdmitResponseRun(t.Context(), session.ResponseRunAdmission{ResponseID: "unrelated", SessionID: "unrelated", OwnerInstanceID: "other-owner"})))
	must.NoErr(t, must.ErrOf(db.Exec(`UPDATE serve_response_lifecycle SET lease_expires_at=0 WHERE response_id='unrelated'`)))
	factory := srv.runtimeFactory
	srv.runtimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		if req.SessionID == good.View.SessionID {
			var state string
			err := db.QueryRow(`SELECT state FROM serve_response_lifecycle WHERE response_id='unrelated'`).Scan(&state)
			if err != nil || state != "running" || srv.responseLifecycleCancel != nil {
				t.Errorf("orphan sweep started before remaining continuations could restore: %s, %v", state, err)
			}
		}
		return factory(ctx, req)
	}
	srv.restoreWebRuns(webReloadState{Owner: owner, Runs: []webRunContinuation{bad, good}})
	failedRun, ok := srv.responseRuns.get(bad.View.Id)
	if !ok {
		t.Fatal("failed response is not replayable")
	}
	assertReloadEventIdentity(t, failedRun, bad, "response.failed")
	goodRun, ok := srv.responseRuns.get(good.View.Id)
	if !ok || goodRun.settled == nil {
		t.Fatal("other incoming response was not resumed")
	}
	waitActiveRunSettled(t, goodRun)
	assertReloadEventIdentity(t, goodRun, good, "response.completed")
	var state, turnState string
	var rev, outputs, checkpoint, seq int64
	err = db.QueryRow(`SELECT l.state,l.final_rev,l.durable_output_count,l.active_ms,l.active_seq,n.state
  FROM serve_response_lifecycle l JOIN notification_turns n ON n.current_response_id=l.response_id
  WHERE l.response_id=?`, bad.View.Id).Scan(&state, &rev, &outputs, &checkpoint, &seq, &turnState)
	if err != nil || state != "failed" || turnState != "settled" || rev != 19 || outputs != 2 || checkpoint != 1000 || seq != 3 {
		t.Fatalf("failed restore did not settle from durable timing: state=%s turn=%s rev=%d outputs=%d checkpoint=%d/%d, %v", state, turnState, rev, outputs, checkpoint, seq, err)
	}
	attention, err := store.GetAttention(t.Context(), bad.View.SessionID)
	if err != nil || attention.Outcome != session.ResponseRunFailed || attention.ResponseID != bad.View.Id {
		t.Fatalf("failed restore attention: %+v %v", attention, err)
	}
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(t.Context(), session.ResponseRunTerminal{ResponseID: bad.View.Id, OwnerInstanceID: owner, FencingToken: bad.View.FencingToken, Outcome: session.ResponseRunFailed})))
	row, err := store.Get(t.Context(), bad.View.SessionID)
	if err != nil || row == nil || row.ActiveMs != 1000 || row.ActiveTurns != 1 {
		t.Fatalf("failed restore must credit the durable sample exactly once: %+v %v", row, err)
	}
}
