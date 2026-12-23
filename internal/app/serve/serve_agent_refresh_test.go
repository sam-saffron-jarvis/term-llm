package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

func saveAgentRefreshFixture(t *testing.T, srv *serveServer, op string, files map[string]map[string]any) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"op": op, "name": "ada", "files": files})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/chat/admin/agents/files", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	srv.httpHandler().ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("%s agent files: status=%d body=%s", op, res.Code, res.Body.String())
	}
}

// TestWebAgentCreateAndEditPromptWindowLifecycle documents the prompt-window
// lifecycle shift for Web agent edits: prompt-only saves do not rebuild live
// runtimes or reset continuations; runtime-affecting saves (agent.yaml/assets)
// rebuild runtimes at the next idle turn while keeping the window's frozen
// prompt across edits and restarts; host compaction and new sessions pick up
// the updated prompt.
func TestWebAgentCreateAndEditPromptWindowLifecycle(t *testing.T) {
	coord := NewSessionInputCoordinator()
	t.Cleanup(SwapProcessSessionInputs(coord))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	ctx := context.Background()
	store := testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "default-model"}}}
	var providers []*serveRuntimePersistentProvider
	factory := func(ctx context.Context, request serveRuntimeRequest) (*serveRuntime, error) {
		provider := &serveRuntimePersistentProvider{}
		runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store, Inputs: request.Inputs, RestoreSettings: request.settings, RestoreAgentSkills: request.agentSkills}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			SessionID: request.SessionID, Platform: runpkg.PlatformWeb, Cwd: request.RuntimeDir, AgentName: request.Agent,
			DeferSession: true, Provider: request.Provider, Model: request.Model, ProviderInstance: provider,
		}, nil)
		if err != nil {
			return nil, err
		}
		providers = append(providers, provider)
		return env.runtime, nil
	}
	newWebServer := func(pin string, names ...string) *serveServer {
		srv := &serveServer{
			cfg: serveServerConfig{ui: true, basePath: "/chat", agentName: pin}, cfgRef: cfg, store: store,
			agentRuntimeFactory: factory, runtimeFactory: factory,
			sessionMgr: newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
				return factory(ctx, serveRuntimeRequest{})
			}),
		}
		srv.installAgentChoices(names)
		t.Cleanup(srv.sessionMgr.Close)
		return srv
	}
	srv := newWebServer("")
	getHTML := func() string {
		res := httptest.NewRecorder()
		srv.httpHandler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/chat/", nil))
		if res.Code != http.StatusOK {
			t.Fatalf("index status=%d body=%s", res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	if got := getHTML(); !strings.Contains(got, `TERM_LLM_AGENT_NAMES=[]`) {
		t.Fatal("initial HTML did not advertise empty choices")
	}
	sub, err := srv.ensureEventBroker().Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.ensureEventBroker().Unsubscribe(sub.ID)
	fixture := func(text string) map[string]any { return map[string]any{"data": []byte(text)} }
	definition := "name: AdaLabel\ndescription: Fixture agent\nmodel: agent-default\ntools:\n  enabled: [read_file]\n"
	saveAgentRefreshFixture(t, srv, "create", map[string]map[string]any{
		"agent.yaml":       fixture(definition),
		"system.md":        fixture("Fixture prompt.\n{{file:prompts/voice.md}}\n"),
		"prompts/voice.md": fixture("FIRST-FIXTURE-VOICE"),
	})
	_, catalog := agentCatalogRequest(t, srv, http.MethodGet)
	if catalog.Selectable == nil || !slices.Equal(*catalog.Selectable, []string{"ada"}) || !catalog.ApprovalActions["ada"] || len(catalog.Agents) != 1 || catalog.Agents[0].Name != "ada" {
		t.Fatalf("live catalog = %#v", catalog)
	}
	if got := getHTML(); !strings.Contains(got, `TERM_LLM_AGENT_NAMES=["ada"]`) || !strings.Contains(got, `TERM_LLM_AGENT_APPROVAL_ACTIONS={"":false,"ada":true}`) {
		t.Fatal("newly loaded HTML still has the old choices or approval metadata")
	}
	select {
	case event := <-sub.Events:
		if event.Type != "agents.changed" || event.SessionID != "" || !serveEventRelevant(event, nil) {
			t.Fatalf("unexpected event: %+v", event)
		}
	default:
		t.Fatal("agent create did not publish a global event")
	}

	id := session.NewID()
	turn := func(body string) string {
		t.Helper()
		status, response := doResponsesFirstParty(t, srv, body, id)
		if status != http.StatusOK {
			t.Fatalf("turn failed: status=%d body=%#v", status, response)
		}
		return response["id"].(string)
	}
	assertProviderPrompt := func(provider *serveRuntimePersistentProvider, want, obsolete string) {
		t.Helper()
		if len(provider.received) != 1 || provider.importCalls != 0 {
			t.Fatalf("expected a fresh provider given one request; requests=%d imports=%d", len(provider.received), provider.importCalls)
		}
		var text strings.Builder
		for _, msg := range provider.received[0] {
			if msg.Role == core.RoleSystem {
				text.WriteString(core.MessageText(msg))
			}
		}
		if got := text.String(); strings.Count(got, want) != 1 || obsolete != "" && strings.Contains(got, obsolete) {
			t.Fatalf("system prompt = %q, want %q exactly once and no %q", got, want, obsolete)
		}
	}
	firstID := turn(`{"input":"first","client_message_id":"first","agent":"ada","provider":"mock","model":"selected-model"}`)
	assertProviderPrompt(providers[0], "FIRST-FIXTURE-VOICE", "")

	// A prompt-only save (prompts/voice.md) neither interrupts a live runtime
	// nor forces a continuation reset / runtime rebuild on the next idle turn.
	first, _ := srv.sessionMgr.Get(id)
	first.setActiveInterrupt(&runtimeInterruptState{})
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"prompts/voice.md": fixture("SECOND-FIXTURE-VOICE"),
	})
	stillActive, _ := srv.sessionMgr.Get(id)
	if stillActive != first || !first.hasActiveRun() {
		t.Fatal("save interrupted the installed runtime")
	}
	first.setActiveInterrupt(nil)
	secondID := turn(fmt.Sprintf(`{"input":"second","client_message_id":"second","previous_response_id":%q}`, firstID))
	if len(providers) != 1 || len(providers[0].received) != 2 || providers[0].importCalls != 1 {
		t.Fatalf("prompt-only save rebuilt runtime or reset warm continuation: providers=%d received=%d imports=%d", len(providers), len(providers[0].received), providers[0].importCalls)
	}
	if !strings.Contains(first.systemPrompt, "FIRST-FIXTURE-VOICE") || strings.Contains(first.systemPrompt, "SECOND-FIXTURE-VOICE") {
		t.Fatalf("prompt-only edit mutated frozen window: %q", first.systemPrompt)
	}

	// Runtime-affecting saves (agent.yaml / opaque assets) still rebuild the
	// runtime on the next idle turn while preserving the frozen window prompt.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"assets/opaque.txt": fixture("opaque asset"),
		"agent.yaml":        fixture(strings.Replace(definition, "agent-default", "changed-default", 1)),
	})
	thirdID := turn(fmt.Sprintf(`{"input":"third","client_message_id":"third","previous_response_id":%q}`, secondID))
	if len(providers) != 2 {
		t.Fatalf("runtime-affecting agent.yaml save did not rebuild runtime: providers=%d", len(providers))
	}
	assertProviderPrompt(providers[1], "FIRST-FIXTURE-VOICE", "SECOND-FIXTURE-VOICE")
	persisted, err := store.Get(ctx, id)
	if err != nil || persisted.Agent != "ada" || persisted.Model != "selected-model" {
		t.Fatalf("session lost its selection: %+v, %v", persisted, err)
	}

	// On cold restart there is no in-process generation cache. The durable
	// prompt window must keep the frozen prompt even after further prompt edits.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{
		"prompts/voice.md": fixture("RESTART-FIXTURE-VOICE"),
	})
	srv.sessionMgr.Close()
	restore := SwapProcessSessionInputs(NewSessionInputCoordinator())
	defer restore()
	srv = newWebServer("ada")
	// Use the durable message cursor that native Recent obtains after restart.
	latest := srv.latestDurableResponseIDForSession(ctx, id)
	if latest == "" || latest != thirdID {
		t.Fatalf("durable response cursor after restart = %q, want %q", latest, thirdID)
	}
	_, pinnedCatalog := agentCatalogRequest(t, srv, http.MethodGet)
	if pinnedCatalog.Selectable == nil || len(*pinnedCatalog.Selectable) != 0 || len(pinnedCatalog.Agents) != 1 {
		t.Fatalf("pinned catalog = %#v, want summary without selectable agents", pinnedCatalog)
	}
	restarted := turn(fmt.Sprintf(`{"input":"after restart","client_message_id":"restart","previous_response_id":%q}`, latest))
	// Cold restart after a prompt-only edit keeps the frozen prompt and
	// preserves durable provider state (no-op resume imports continuation).
	if len(providers) != 3 || providers[2].importCalls != 1 {
		t.Fatalf("cold no-op restart did not preserve provider state: providers=%d imports=%d", len(providers), providers[2].importCalls)
	}
	rt, ok := srv.sessionMgr.Get(id)
	if !ok {
		t.Fatal("restarted runtime missing")
	}
	if !strings.Contains(rt.systemPrompt, "FIRST-FIXTURE-VOICE") || strings.Contains(rt.systemPrompt, "RESTART-FIXTURE-VOICE") {
		t.Fatalf("cold restart did not keep frozen prompt: %q", rt.systemPrompt)
	}

	// A host compaction re-renders and pins the updated prompt for the new window.
	if _, err := rt.compactSession(ctx, id); err != nil {
		t.Fatalf("compactSession: %v", err)
	}
	// Further prompt edits after compaction do not disturb the newly pinned window.
	saveAgentRefreshFixture(t, srv, "update", map[string]map[string]any{"prompts/voice.md": fixture("POST-COMPACT-VOICE")})
	postCompactCursor := srv.latestDurableResponseIDForSession(ctx, id)
	turn(fmt.Sprintf(`{"input":"after compaction","client_message_id":"post-compact","previous_response_id":%q}`, postCompactCursor))
	_ = restarted
	lastReq := providers[2].received[len(providers[2].received)-1]
	var postCompactPrompt strings.Builder
	for _, msg := range lastReq {
		if msg.Role == core.RoleSystem {
			postCompactPrompt.WriteString(core.MessageText(msg))
		}
	}
	if got := postCompactPrompt.String(); strings.Count(got, "RESTART-FIXTURE-VOICE") != 1 || strings.Contains(got, "FIRST-FIXTURE-VOICE") || strings.Contains(got, "POST-COMPACT-VOICE") {
		t.Fatalf("post-compaction prompt = %q, want RESTART-FIXTURE-VOICE only", got)
	}
}
