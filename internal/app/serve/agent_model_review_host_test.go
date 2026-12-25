package serve

import (
	"context"
	"errors"

	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestSkillChildRunnerRecoversPersistedParentWhenRuntimeUnavailable(t *testing.T) {
	cfg, agentDir := modelAllowlistFixture(t, "debug:allowed")
	store := sessiontest.New(t)
	sess := &session.Session{ID: session.NewID(), Agent: agentDir, Provider: "debug", ProviderKey: "debug", Model: "allowed", ModelPolicy: modelpolicy.Policy{}.With("ancestor", []string{"debug:*"})}
	must.NoErr(t, store.Create(context.Background(), sess))
	s := &serveServer{cfgRef: cfg, store: store}
	child, err := s.serveSkillChildRunner(context.Background(), sess.ID, nil)
	must.NoErr(t, err)
	runner, ok := child.(*SpawnAgentRunner)
	if !ok {
		t.Fatalf("child runner = %T", child)
	}
	defer ShutdownSpawnAgentRunner(runner)
	state := runner.modelPolicyState()
	if state.Provider != "debug" || state.Model != "allowed" || len(state.Policy.Rules) != 2 {
		t.Fatalf("parent state = %+v", state)
	}
	if err := state.Policy.CheckWithConfig(cfg, "grandchild", "other", "denied"); err == nil || !strings.Contains(err.Error(), "ancestor") {
		t.Fatalf("missing parent denial: %v", err)
	}
	if _, err := s.serveSkillChildRunner(context.Background(), "missing-session", nil); err == nil {
		t.Fatal("missing parent was launched unrestricted")
	}
}

func TestSessionModelPolicyMissingAgentVersusInvalidDefinition(t *testing.T) {
	cfg, dir := modelAllowlistFixture(t, "debug:allowed")
	s := &serveServer{cfgRef: cfg}
	persisted := modelpolicy.Policy{}.With("ancestor", []string{"debug:*"})
	sess := &session.Session{Agent: dir, ModelPolicy: persisted}
	policy, err := s.sessionModelPolicy(sess)
	if err != nil || len(policy.Rules) != 2 {
		t.Fatalf("valid agent = %+v, %v", policy, err)
	}
	must.NoErr(t, os.Remove(filepath.Join(dir, "agent.yaml")))
	policy, err = s.sessionModelPolicy(sess)
	if err != nil || len(policy.Rules) != 1 {
		t.Fatalf("deleted agent = %+v, %v", policy, err)
	}
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: reviewer\nallowed_models: [\n"), 0600))
	if _, err := s.sessionModelPolicy(sess); err == nil {
		t.Fatal("invalid definition lifted agent policy")
	}
}

func TestLiveControlStoreFailureDoesNotFallOpen(t *testing.T) {
	store := sessiontest.New(t)
	must.NoErr(t, store.Close())
	srv := &serveServer{cfgRef: &config.Config{DefaultProvider: "debug"}, store: store}
	if _, err := srv.newLiveControlProvider(context.Background(), "missing"); err == nil {
		t.Fatal("store failure permitted live control")
	}
}

func TestRunnerGrandchildInheritsRootRuleThroughUnrestrictedMiddle(t *testing.T) {
	cfg, rootAgent := modelAllowlistFixture(t, "debug:allowed")
	middle := filepath.Join(t.TempDir(), "middle")
	must.NoErr(t, os.MkdirAll(middle, 0700))
	must.NoErr(t, os.WriteFile(filepath.Join(middle, "agent.yaml"), []byte("name: middle\n"), 0600))
	store := sessiontest.New(t)
	runner := &cmdRunner{baseCfg: cfg, defaults: cmdRunnerOptions{Store: store}}
	root, err := runner.prepare(context.Background(), runpkg.Request{AgentName: rootAgent, Platform: runpkg.PlatformJob, Persist: true}, nil)
	must.NoErr(t, err)
	defer root.Close()
	middleRun, err := runner.prepare(context.Background(), runpkg.Request{AgentName: middle, Platform: runpkg.PlatformJob, Persist: true, IsSubagent: true, ModelPolicy: root.runtime.modelPolicy, ParentModel: runpkg.ParentModel{Provider: root.runtime.providerKey, Model: root.modelName}}, nil)
	must.NoErr(t, err)
	defer middleRun.Close()
	saved, err := store.Get(context.Background(), middleRun.req.SessionID)
	if err != nil || saved == nil || len(saved.ModelPolicy.Rules) != 1 {
		t.Fatalf("middle policy = %+v, %v", saved, err)
	}
	parent := runpkg.ParentModel{Provider: middleRun.runtime.providerKey, Model: middleRun.modelName}
	grandchild := runpkg.Request{AgentName: middle, Platform: runpkg.PlatformJob, Persist: true, IsSubagent: true, ModelPolicy: middleRun.runtime.modelPolicy, ParentModel: parent}
	_, err = runner.prepare(context.Background(), func() runpkg.Request { denied := grandchild; denied.Model = "other:denied"; return denied }(), nil)
	if err == nil || !strings.Contains(err.Error(), "reviewer") {
		t.Fatalf("grandchild escaped root rule: %v", err)
	}
	admitted, err := runner.prepare(context.Background(), grandchild, nil)
	must.NoErr(t, err)
	defer admitted.Close()
	saved, err = store.Get(context.Background(), admitted.req.SessionID)
	if err != nil || saved == nil || len(saved.ModelPolicy.Rules) != 1 {
		t.Fatalf("grandchild inherited policy = %+v, %v", saved, err)
	}
}

func TestUnrestrictedAuxiliaryCandidateParity(t *testing.T) {
	cfg := &config.Config{DefaultProvider: "fallback", Providers: map[string]config.ProviderConfig{
		"session":  {Type: config.ProviderTypeOpenAICompat, BaseURL: "https://session.example.test/v1", Model: "main"},
		"fallback": {Model: "main", FastProvider: "debug", FastModel: "random"},
	}}
	rt := &serveRuntime{providerKey: "session", defaultModel: "main"}
	got, err := interruptFastProvider(cfg, rt)
	if err != nil || got == nil {
		t.Fatalf("unrestricted interrupt candidate = %v, %v; want default provider fast target", got, err)
	}
	rt.modelPolicy = modelpolicy.Policy{}.With("boss", []string{"session:main", "debug:random"})
	got, err = interruptFastProvider(cfg, rt)
	if err != nil || got == nil {
		t.Fatalf("restricted interrupt candidate = %v, %v", got, err)
	}
}

// The legacy tool-setup helper is test-only; admission belongs to the real
// cmdRunner.prepare path, not a second selection using missing CLI flags.
func TestLegacySetupAgentToolsDoesNotRunSeparateModelAdmission(t *testing.T) {
	cfg := &config.Config{}
	runner := &SpawnAgentRunner{cfg: cfg}
	runner.SetModelPolicySource(func() ParentModelState {
		return ParentModelState{Policy: modelpolicy.Policy{}.With("boss", []string{"debug:allowed"}), Provider: "other", Model: "denied"}
	})
	engine := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	agent := &agents.Agent{Name: "parent", Tools: agents.ToolsConfig{Enabled: []string{tools.SpawnAgentToolName}}}
	must.NoErr(t, must.ErrOf(runner.setupAgentTools(cfg, engine, agent, 0, "child-session")), "legacy setup rejected an unrelated model")
}

func TestUnrestrictedTitleRefinePreservesConfiguredProviderError(t *testing.T) {
	store := newTitleRefineTestStore(t, "title-parity")
	addTitleRefineMessage(t, store, "title-parity", core.UserText("name this conversation"))
	calls := 0
	s := &serveServer{cfgRef: &config.Config{}, store: store, titleProviderFactory: func(*config.Config) (core.Provider, error) { calls++; return nil, errors.New("legacy title failure") }}
	w := httptest.NewRecorder()
	s.handleSessionTitleRefine(w, httptest.NewRequest(http.MethodPost, "/v1/sessions/title-parity/title/refine", strings.NewReader(`{"preview":true}`)), "title-parity")
	if calls != 1 || w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "failed to create fast title provider: legacy title failure") {
		t.Fatalf("unrestricted title calls=%d status=%d body=%s", calls, w.Code, w.Body.String())
	}
}

func TestUnrestrictedAutoTitleFastProviderPreservesBothErrors(t *testing.T) {
	cfg := &config.Config{DefaultProvider: "fallback", Providers: map[string]config.ProviderConfig{
		"primary":  {FastProvider: "missing-primary", FastModel: "fast"},
		"fallback": {FastProvider: "missing-fallback", FastModel: "fast"},
	}}
	s := &serveServer{cfgRef: cfg}
	_, err := s.fastProvider("primary")
	if err == nil || !strings.Contains(err.Error(), `"primary" and "fallback"`) {
		t.Fatalf("unrestricted fast fallback error = %v", err)
	}
	store := sessiontest.New(t)
	sess := &session.Session{ID: session.NewID(), Provider: "primary", ProviderKey: "primary", Model: "main"}
	must.NoErr(t, store.Create(context.Background(), sess))
	s.store = store
	_, err = s.newLiveControlProvider(context.Background(), sess.ID)
	if err == nil || !strings.Contains(err.Error(), `"primary" and "fallback"`) {
		t.Fatalf("unrestricted live control fast fallback error = %v", err)
	}
}

func TestInvalidPersistedAgentBlocksAuxiliaryWork(t *testing.T) {
	store := newServeAutoTitleTestStore(t, "invalid-agent-title")
	cfg, agentDir := modelAllowlistFixture(t, "debug:allowed")
	cfg.Serve.AutoTitle = true
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte("name: reviewer\nallowed_models: [\n"), 0600))
	sess, err := store.Get(context.Background(), "invalid-agent-title")
	must.NoErr(t, err)
	sess.Agent = agentDir
	must.NoErr(t, store.Update(context.Background(), sess))
	calls := 0
	s := &serveServer{cfgRef: cfg, store: store, autoTitleProviderFactory: func(string) (core.Provider, error) { calls++; return mockprovider.NewMockProvider("title"), nil }, serveLiveComponent: serveLiveComponent{liveControlProviderFactory: func(string) (core.Provider, error) { calls++; return mockprovider.NewMockProvider("control"), nil }}}
	s.scheduleAutoTitle(sess.ID, "debug")
	s.autoTitles.Wait()
	if calls != 0 {
		t.Fatalf("invalid agent allowed auto-title provider: %d calls", calls)
	}
	if _, err := s.newLiveControlProvider(context.Background(), sess.ID); err == nil {
		t.Fatal("invalid agent allowed live control")
	}
	if calls != 0 {
		t.Fatalf("invalid agent allowed live provider: %d calls", calls)
	}
}

func TestDisallowedExplicitLiveControlTargetRechecksFallback(t *testing.T) {
	store := sessiontest.New(t)
	cfg := &config.Config{DefaultProvider: "debug", Providers: map[string]config.ProviderConfig{"debug": {Model: "allowed"}, "other": {Model: "denied"}}}
	cfg.Live.ControlProvider = "other"
	cfg.Live.ControlModel = "denied"
	sess := &session.Session{ID: session.NewID(), Provider: "debug", ProviderKey: "debug", Model: "allowed", ModelPolicy: modelpolicy.Policy{}.With("boss", []string{"debug:allowed"})}
	must.NoErr(t, store.Create(context.Background(), sess))
	s := &serveServer{cfgRef: cfg, store: store}
	provider, err := s.newLiveControlProvider(context.Background(), sess.ID)
	if err != nil || provider == nil {
		t.Fatalf("checked main fallback = %v, %v", provider, err)
	}
	sess.Model = "denied"
	must.NoErr(t, store.Update(context.Background(), sess))
	if _, err := s.newLiveControlProvider(context.Background(), sess.ID); err == nil || !strings.Contains(err.Error(), "boss") {
		t.Fatalf("unrestricted fallback was created: %v", err)
	}
}
