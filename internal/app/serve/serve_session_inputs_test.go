package serve

import (
	"context"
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
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

// Regression for the saved-prompt/retired-local-tools shape seen in 7835,
// updated for durable prompt-window freezing: legacy saved leading prompts are
// seeded and frozen (server default prompt flags never bust cache), while
// configured local tools are always resolved fresh so revocations apply live.
func TestSessionInputUIWrappedSQLiteRealRegistry(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	ctx := context.Background()
	dir := t.TempDir()
	raw := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	store := &session.LoggingStore{Store: raw}
	cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "mock-model"}}}
	sess := &session.Session{ID: session.NewID(), Provider: "mock", ProviderKey: "mock", Model: "mock-model", Mode: session.ModeChat, CWD: dir, Tools: "read_file", Search: true, LastTotalTokens: 321, LastMessageCount: 2}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	for i, msg := range []core.Message{core.SystemText("old prompt"), core.UserText("history"), core.AssistantText("preserve answer")} {
		if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, msg, i)); err != nil {
			t.Fatal(err)
		}
	}
	stateStore, _ := raw.(session.ProviderStateStore)
	for _, key := range []string{"mock", "other"} {
		if err := stateStore.SaveProviderState(ctx, sess.ID, key, []byte("old state")); err != nil {
			t.Fatal(err)
		}
	}
	prompt, toolSetting := "current prompt", "shell,view_image,spawn_agent"
	failFactory := false
	srv := &serveServer{store: store, cfgRef: cfg}
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		if failFactory {
			return nil, errors.New("construction failed")
		}
		runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store, Inputs: request.Inputs, RestoreSettings: request.settings, RestoreAgentSkills: request.agentSkills, Tools: toolSetting, ToolsSet: true, SystemMessage: prompt, SystemMessageSet: true, WireSpawn: WireSpawnAgentRunner}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{SessionID: request.SessionID, Platform: runpkg.PlatformWeb, Cwd: request.RuntimeDir, DeferSession: true, ProviderInstance: mockprovider.NewMockProvider("mock")}, nil)
		if err != nil {
			return nil, err
		}
		return env.runtime, nil
	}
	srv.agentRuntimeFactory = factory
	srv.runtimeFactory = factory
	srv.sessionMgr = newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) { return factory(ctx, serveRuntimeRequest{}) })
	t.Cleanup(srv.sessionMgr.Close)
	// A compatibility request may warm the runtime but must not repair durable
	// prompt rows or establish once-per-process readiness.
	compat, _, err := srv.runtimeForRequest(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ProcessSessionInputs().Ready(store, sess.ID) != nil {
		t.Fatal("compat initiated refresh")
	}
	rows, _ := store.GetMessages(ctx, sess.ID, 0, 0)
	if rows[0].TextContent != "old prompt" {
		t.Fatal("compat changed prompt")
	}
	request := serveRuntimeRequest{SessionID: sess.ID, RefreshInputs: true}
	binding := serveWorkspaceBinding{RuntimeDir: dir}
	failFactory = true
	if _, err := srv.prepareUIRuntime(ctx, request, binding); err == nil {
		t.Fatal("expected construction failure")
	}
	if current, _ := srv.sessionMgr.Get(sess.ID); current != compat {
		t.Fatal("failed candidate displaced runtime")
	}
	if ProcessSessionInputs().Ready(store, sess.ID) != nil {
		t.Fatal("failed preparation marked ready")
	}
	failFactory = false
	prepared, err := srv.prepareUIRuntime(ctx, request, binding)
	if err != nil {
		t.Fatal(err)
	}
	if total, _ := prepared.engine.ContextEstimateBaseline(); total != 321 {
		t.Fatalf("candidate lost context estimate: %d", total)
	}
	if prepared == compat {
		t.Fatal("stale hydrated prompt runtime was reused")
	}
	for _, name := range []string{"shell", "view_image", "spawn_agent"} {
		if _, ok := prepared.engine.Tools().Get(name); !ok {
			t.Fatalf("%s not executable", name)
		}
	}
	if _, ok := prepared.engine.Tools().Get("read_file"); ok {
		t.Fatal("retired configured tool remains executable")
	}
	rows, _ = store.GetMessages(ctx, sess.ID, 0, 0)
	if rows[0].TextContent != "old prompt" || rows[1].TextContent != "history" || rows[2].TextContent != "preserve answer" {
		t.Fatalf("wrong history (legacy prompt must stay frozen): %+v", rows)
	}
	if prepared.systemPrompt != "old prompt" {
		t.Fatalf("prepared prompt = %q, want frozen legacy %q", prepared.systemPrompt, "old prompt")
	}
	persisted, _ := store.Get(ctx, sess.ID)
	if persisted.Tools != toolSetting || persisted.Model != sess.Model || persisted.Search != sess.Search || persisted.LastTotalTokens != 321 {
		t.Fatalf("unrelated settings changed: %+v", persisted)
	}
	for _, key := range []string{"mock", "other"} {
		blob, err := stateStore.LoadProviderState(ctx, sess.ID, key)
		if err != nil || len(blob) > 0 {
			t.Fatalf("old continuation survived: %q %v", blob, err)
		}
	}
	if _, err := srv.sessionMgr.pinCurrentRuntime(sess.ID, compat); !errors.Is(err, errServeSessionBusy) {
		t.Fatal("retired runtime admitted")
	}
	// Config changes do not cause another selection on subsequent UI or compat.
	prompt, toolSetting = "later config", "read_file"
	again, err := srv.prepareUIRuntime(ctx, request, binding)
	if err != nil || again != prepared {
		t.Fatalf("cache hit: %v", err)
	}
	again, _, err = srv.runtimeForRequest(ctx, sess.ID)
	if err != nil || again != prepared {
		t.Fatalf("UI then compat: %v", err)
	}
	srv.syncPersistedSessionRuntime(ctx, sess.ID, prepared, "mock-model", "", "", false, "", false)
	persisted, _ = store.Get(ctx, sess.ID)
	if persisted.Tools != "shell,view_image,spawn_agent" {
		t.Fatal("metadata save reverted Tools")
	}
	exec, swapErr := srv.beginResponseModelSwap(ctx, sess.ID, responseModelSwapPlan{enabled: true, previousProvider: "mock", previousModel: "mock-model", requestedProvider: "mock", requestedModel: "next-model"}, nil)
	if swapErr != nil {
		t.Fatal(swapErr)
	}
	if exec.candidate.inputs.Load() != prepared.inputs.Load() || exec.candidate.systemPrompt != prepared.systemPrompt {
		t.Fatal("model swap reselected prompt")
	}
	if exec.candidate.toolsSetting != "read_file" {
		t.Fatalf("model swap did not resolve live tools fresh: %q", exec.candidate.toolsSetting)
	}
	exec.markRolledBack()
	srv.restoreModelSwapRollback(ctx, sess.ID, exec, exec.candidate, "failed", "naive")
	persisted, _ = store.Get(ctx, sess.ID)
	if persisted.Tools != prepared.toolsSetting {
		t.Fatal("model-swap rollback reverted tools")
	}
	if err := stateStore.SaveProviderState(ctx, sess.ID, "mock", []byte("valid fresh state")); err != nil {
		t.Fatal(err)
	}
	// Eviction/model-only recreation keeps the frozen prompt while resolving
	// current live tool permissions fresh (tools are never snapshotted).
	replacement, err := srv.createRequestRuntime(ctx, serveRuntimeRequest{SessionID: sess.ID, RuntimeDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	if replacement.systemPrompt != "old prompt" {
		t.Fatalf("recreated prompt: %q, want frozen %q", replacement.systemPrompt, "old prompt")
	}
	if _, ok := replacement.engine.Tools().Get("read_file"); !ok {
		t.Fatal("recreated registry did not resolve live tools fresh")
	}
	if _, ok := replacement.engine.Tools().Get("spawn_agent"); ok {
		t.Fatal("recreated registry kept revoked tool from stale snapshot")
	}
	valid, err := stateStore.LoadProviderState(ctx, sess.ID, "mock")
	if err != nil || string(valid) != "valid fresh state" {
		t.Fatal("recreation invalidated fresh continuation")
	}
}

// Failing hydration occurs after the narrow transaction has committed. The
// obsolete provider/history must not be restored, even for a fresh replacement.
type inputRefreshHistoryFailure struct{ session.Store }

func (s inputRefreshHistoryFailure) GetMessages(context.Context, string, int, int) ([]session.Message, error) {
	return nil, errors.New("hydrate failed")
}

func TestSessionInputPostCommitFailureRetiresOldRuntime(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	sess := &session.Session{ID: session.NewID(), Tools: "", Provider: "mock", ProviderKey: "mock", Model: "mock"}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if err := store.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.SystemText("obsolete"), 0)); err != nil {
		t.Fatal(err)
	}
	// Explicitly invalidate the prompt window (as a rebind/reset does) so the
	// next preparation performs a real durable commit before hydration fails.
	if err := session.InvalidatePromptWindow(ctx, store, sess.ID); err != nil {
		t.Fatal(err)
	}
	srv := newTestServeServer()
	srv.store = store
	t.Cleanup(srv.sessionMgr.Close)
	old, _, err := srv.runtimeForRequest(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	broken := true
	srv.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		provider := mockprovider.NewMockProvider("mock")
		rt := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), store: store, systemPrompt: "selected", baseSystemPrompt: "selected"}
		if broken {
			rt.store = inputRefreshHistoryFailure{Store: store}
		}
		return rt, nil
	}
	req := serveRuntimeRequest{SessionID: sess.ID, RefreshInputs: true}
	if _, err := srv.prepareUIRuntime(ctx, req, serveWorkspaceBinding{}); !errors.Is(err, errServeSessionPersistence) {
		t.Fatalf("preparation = %v", err)
	}
	if _, ok := srv.sessionMgr.Get(sess.ID); ok {
		t.Fatal("obsolete runtime survived committed refresh failure")
	}
	if ProcessSessionInputs().Ready(store, sess.ID) != nil {
		t.Fatal("failed publication marked ready")
	}
	rows, _ := store.GetMessages(ctx, sess.ID, 0, 0)
	if rows[0].TextContent != "selected" {
		t.Fatal("test did not reach durable commit")
	}
	if _, err := srv.sessionMgr.pinCurrentRuntime(sess.ID, old); !errors.Is(err, errServeSessionBusy) {
		t.Fatal("obsolete runtime admitted")
	}
	broken = false
	rt, err := srv.prepareUIRuntime(ctx, req, serveWorkspaceBinding{})
	if err != nil || rt.inputs.Load() == nil {
		t.Fatalf("idempotent retry failed: %v", err)
	}
}

func TestSessionInputBusyAndCancelledPreparationDoesNotDisplaceRuntime(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock"}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	srv := newTestServeServer()
	srv.store = store
	t.Cleanup(srv.sessionMgr.Close)
	old, _, err := srv.runtimeForRequest(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	req := serveRuntimeRequest{SessionID: sess.ID, RefreshInputs: true}
	for _, busy := range []string{"admission", "compaction", "runtime", "side"} {
		t.Run(busy, func(t *testing.T) {
			release := func() {}
			switch busy {
			case "admission":
				var err error
				release, err = srv.sessionMgr.pinCurrentRuntime(sess.ID, old)
				if err != nil {
					t.Fatal(err)
				}
			case "compaction":
				old.compacting.Store(true)
				release = func() { old.compacting.Store(false) }
			case "runtime":
				old.mu.Lock()
				release = old.mu.Unlock
			case "side":
				release = holdSideQuestion(t, old)
			}
			defer release()
			if _, err := srv.prepareUIRuntime(ctx, req, serveWorkspaceBinding{}); !errors.Is(err, errServeSessionBusy) {
				t.Fatalf("busy preparation = %v", err)
			}
			if current, _ := srv.sessionMgr.Get(sess.ID); current != old {
				t.Fatal("busy runtime displaced")
			}
			if ProcessSessionInputs().Ready(store, sess.ID) != nil {
				t.Fatal("busy session marked ready")
			}
		})
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := srv.prepareUIRuntime(cancelled, req, serveWorkspaceBinding{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestSessionInputNoopKeepsLiveProviderAndEstimate(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock"}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	srv := newTestServeServer()
	srv.store = store
	t.Cleanup(srv.sessionMgr.Close)
	old, _, err := srv.runtimeForRequest(ctx, sess.ID)
	if err != nil {
		t.Fatal(err)
	}
	old.store = store
	old.engine.SetContextEstimateBaseline(12345, 2)
	rt, err := srv.prepareUIRuntime(ctx, serveRuntimeRequest{SessionID: sess.ID, RefreshInputs: true}, serveWorkspaceBinding{})
	if err != nil {
		t.Fatal(err)
	}
	if rt != old || rt.inputs.Load() == nil {
		t.Fatal("no-op reset a correctly configured live runtime")
	}
	total, count := rt.engine.ContextEstimateBaseline()
	if total != 12345 || count != 2 {
		t.Fatal("refresh erased context estimates")
	}
}

func TestSessionInputEditedDuringActivityKeepsFollowUpOwner(t *testing.T) {
	coord := NewSessionInputCoordinator()
	t.Cleanup(SwapProcessSessionInputs(coord))
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	sess := &session.Session{ID: session.NewID(), Agent: "ada", Provider: "mock", Model: "mock-model"}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	srv := newTestServeServer()
	srv.store = store
	t.Cleanup(srv.sessionMgr.Close)
	prompt, toolsVal, builds, fail := "old", "read_file", 0, false
	srv.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		builds++
		if fail {
			return nil, errors.New("test preparation failure")
		}
		rt, err := srv.sessionMgr.factory(ctx)
		if err == nil {
			rt.agentName, rt.systemPrompt, rt.toolsSetting = req.Agent, prompt, toolsVal
			if req.Inputs != nil && req.Inputs.PromptFrozen {
				rt.applyFrozenPrompt(req.Inputs.Prompt)
			}
		}
		return rt, err
	}
	req := serveRuntimeRequest{SessionID: sess.ID, RefreshInputs: true}
	prepare := func() (*serveRuntime, error) { return srv.prepareUIRuntime(ctx, req, serveWorkspaceBinding{}) }
	old, err := prepare()
	if err != nil {
		t.Fatal(err)
	}
	before := old.inputs.Load()
	runs := srv.ensureResponseRuns()
	if !runs.trySetActiveRun(sess.ID, "running") {
		t.Fatal("could not reserve active response")
	}
	t.Cleanup(func() { runs.clearActiveRun(sess.ID, "running") })
	coord.AgentChanged("ada")
	prompt, toolsVal = "edited", "view_image"
	// Responses selects the runtime here before validating the response ID
	// or claiming a follow-up. Reserve the real active slot while also owning
	// the runtime mutex, as a streaming run does after admission.
	old.mu.Lock()
	active, err := prepare()
	old.mu.Unlock()
	if err != nil || active != old || builds != 1 || coord.Ready(store, sess.ID) != before {
		t.Fatalf("active follow-up changed runtime or selection: runtime=%p error=%v builds=%d", active, err, builds)
	}
	runs.clearActiveRun(sess.ID, "running")

	fail = true
	if _, err := prepare(); err == nil || coord.Ready(store, sess.ID) != before {
		t.Fatalf("failed idle refresh lost the last ready selection: %v", err)
	}
	fail = false
	next, err := prepare()
	if err != nil || next == old || next.inputs.Load().Prompt != "old" || next.toolsSetting != "view_image" {
		t.Fatalf("first successful idle turn did not refresh tools while keeping frozen prompt: %p prompt=%q tools=%q err=%v", next, next.inputs.Load().Prompt, next.toolsSetting, err)
	}
	if again, err := prepare(); err != nil || again != next || builds != 3 {
		t.Fatalf("refreshed inputs were not reused: %p %v builds=%d", again, err, builds)
	}
}

func TestSessionInputResponsesEditDuringPreparation(t *testing.T) {
	coord := NewSessionInputCoordinator()
	t.Cleanup(SwapProcessSessionInputs(coord))
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "test.db"))
	srv := newTestServeServer("answer")
	srv.store, srv.cfg.agentNames = store, []string{"ada"}
	t.Cleanup(srv.sessionMgr.Close)
	entered, proceed := make(chan struct{}), make(chan struct{})
	var providers []*mockprovider.MockProvider
	srv.agentRuntimeFactory = func(ctx context.Context, req serveRuntimeRequest) (*serveRuntime, error) {
		rt, err := srv.sessionMgr.factory(ctx)
		if err != nil {
			return nil, err
		}
		providers = append(providers, rt.provider.(*mockprovider.MockProvider))
		rt.agentName, rt.systemPrompt, rt.toolsSetting = req.Agent, "edited prompt", "view_image"
		if req.Inputs != nil && req.Inputs.PromptFrozen {
			rt.applyFrozenPrompt(req.Inputs.Prompt)
		}
		if len(providers) == 1 {
			rt.systemPrompt, rt.toolsSetting = "original prompt", "read_file"
			close(entered)
			select {
			case <-proceed:
			case <-ctx.Done():
				rt.Close()
				return nil, ctx.Err()
			}
		}
		return rt, nil
	}
	id := session.NewID()
	type result struct {
		status int
		body   map[string]any
	}
	done := make(chan result, 1)
	go func() {
		status, body := doResponsesFirstParty(t, srv, `{"input":"first","client_message_id":"first","agent":"ada"}`, id)
		done <- result{status, body}
	}()
	select {
	case <-entered:
	case first := <-done:
		t.Fatalf("request did not reach preparation: %#v", first)
	case <-time.After(5 * time.Second):
		close(proceed)
		t.Fatal("request did not start preparation")
	}
	coord.AgentChanged("ada")
	close(proceed)
	first := <-done
	if first.status != http.StatusOK || len(providers) != 1 || len(providers[0].Requests) != 1 {
		t.Fatalf("in-flight request did not complete exactly once: %#v", first)
	}
	status, body := doResponsesFirstParty(t, srv, fmt.Sprintf(`{"input":"second","client_message_id":"second","previous_response_id":%q}`, first.body["id"]), id)
	if status != http.StatusOK || len(providers) != 2 || len(providers[1].Requests) != 1 {
		t.Fatalf("next request did not rebuild and execute exactly once: %d %#v", status, body)
	}
	// Lifecycle shift: runtime-affecting AgentChanged rebuilds the runtime for
	// live tool/config updates while keeping the session's pinned prompt frozen.
	if got := core.MessageText(providers[1].Requests[0].Messages[0]); got != "original prompt" {
		t.Fatalf("next reply uses %q, want frozen original prompt", got)
	}
	persisted, err := store.Get(context.Background(), id)
	if err != nil || persisted.Tools != "view_image" {
		t.Fatalf("rebuilt runtime did not commit fresh tools: %+v %v", persisted, err)
	}
}
