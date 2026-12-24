package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/tools"
)

func postServeAgentPreferences(t *testing.T, srv *serveServer, body string, wantStatus int) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/chat/admin/agents/preferences", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.httpHandler().ServeHTTP(rr, req)
	if rr.Code != wantStatus {
		t.Fatalf("status=%d body=%s, want %d", rr.Code, rr.Body.String(), wantStatus)
	}
	return rr.Body.Bytes()
}

func TestServeAgentPreferencesSearchOnWarmSession(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	srv := newTestServeServer()
	srv.cfg = serveServerConfig{ui: true, basePath: "/chat"}
	srv.cfgRef = &config.Config{
		DefaultProvider: "debug",
		Providers:       map[string]config.ProviderConfig{"debug": {Model: "default-model"}},
		Agents:          config.AgentsConfig{UseBuiltin: true},
	}
	srv.store = testutil.NewSessionInputStore(t, filepath.Join(t.TempDir(), "sessions.db"))
	t.Cleanup(srv.closeEventBroker)
	t.Cleanup(srv.sessionMgr.Close)
	srv.agentRuntimeFactory = newServeAgentRuntimeFactory(serveAgentRuntimeOptions{
		flags: serveRuntimeFixtureOptions(), cfg: srv.cfgRef, store: srv.store,
		approval: runapproval.ResolvedMode{Mode: tools.ModePrompt}, approvalErrWriter: io.Discard,
	}, func() *serveServer { return srv })

	req := serveRuntimeRequest{SessionID: session.NewID(), Agent: "developer", RefreshInputs: true}
	binding := serveWorkspaceBinding{RuntimeDir: t.TempDir()}
	checkSearch := func(want bool) {
		t.Helper()
		rt, err := srv.prepareUIRuntime(t.Context(), req, binding)
		if err != nil {
			t.Fatal(err)
		}
		turn := srv.buildResponsesLLMRequest(responsesCreateRequest{}, rt, req.SessionID, true)
		if turn.Search != want {
			t.Fatalf("search on next turn = %v, want %v", turn.Search, want)
		}
	}
	var snapshot config.AgentPreferencesSnapshot
	post := func(body string) {
		t.Helper()
		if err := json.Unmarshal(postServeAgentPreferences(t, srv, body, http.StatusOK), &snapshot); err != nil {
			t.Fatal(err)
		}
	}
	checkSearch(true) // Warm the session with the built-in default.
	post(`{"op":"read","name":"developer"}`)
	post(`{"op":"update","name":"developer","patch":{"search":false},"if_match":"` + snapshot.Revision + `"}`)
	checkSearch(false)
	post(`{"op":"update","name":"developer","patch":{"search":null},"if_match":"` + snapshot.Revision + `"}`)
	checkSearch(true)
}

func TestServeAgentPreferencesAppliesLiveWithoutWeakeningInMemoryPolicy(t *testing.T) {
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	// On-disk config.yaml has diverged: it does NOT contain the stricter
	// in-memory allowed_models or shell restrictions.
	cfgDir := filepath.Join(home, "term-llm")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("default_provider: debug\nagents:\n  use_builtin: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	autoRunFalse := false
	baseCfg := &config.Config{
		DefaultProvider: "debug",
		Providers: map[string]config.ProviderConfig{
			"debug": {Model: "default-model", FastModel: "fast-model"},
		},
		Agents: config.AgentsConfig{
			UseBuiltin: true,
			Preferences: map[string]config.AgentPreference{
				"developer": {
					AllowedModels: []string{"debug:default-model"},
					ShellAllow:    []string{"git status"},
					ShellAutoRun:  &autoRunFalse,
				},
			},
		},
	}

	srv := &serveServer{
		cfg:    serveServerConfig{ui: true, basePath: "/chat"},
		cfgRef: baseCfg,
	}
	t.Cleanup(srv.closeEventBroker)
	srv.installAgentChoices([]string{"developer", "reviewer"})

	// Warm SpawnAgentRunner attached to an already-open parent session.
	spawnRunner, err := NewSpawnAgentRunnerWithStore(srv.currentConfig(), false, nil, nil, "parent")
	if err != nil {
		t.Fatal(err)
	}
	spawnRunner.liveCfg.Set(&srv.liveCfg)

	var initial config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postServeAgentPreferences(t, srv, `{"op":"read","name":"developer"}`, http.StatusOK), &initial); err != nil {
		t.Fatal(err)
	}

	// Update ONLY max_turns, search, tools_enabled, and mcp: [] on builtin developer.
	var updated config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postServeAgentPreferences(t, srv,
		`{"op":"update","name":"developer","patch":{"max_turns":17,"search":false,"tools_enabled":["read_file"],"mcp":[]},"if_match":"`+initial.Revision+`"}`,
		http.StatusOK,
	), &updated); err != nil {
		t.Fatal(err)
	}

	// 1. Live snapshot merged ONLY patched fields and preserved in-memory policies
	// even though config.yaml on disk did not have them.
	livePref := srv.currentConfig().Agents.Preferences["developer"]
	if livePref.MaxTurns == nil || *livePref.MaxTurns != 17 ||
		livePref.Search == nil || *livePref.Search != false ||
		!reflect.DeepEqual(livePref.ToolsEnabled, []string{"read_file"}) ||
		livePref.MCP == nil || len(*livePref.MCP) != 0 {
		t.Fatalf("live preference did not apply patch: %+v", livePref)
	}
	if !reflect.DeepEqual(livePref.AllowedModels, []string{"debug:default-model"}) ||
		!reflect.DeepEqual(livePref.ShellAllow, []string{"git status"}) ||
		livePref.ShellAutoRun == nil || *livePref.ShellAutoRun != false {
		t.Fatalf("live policy weakened after update: %+v", livePref)
	}
	// Original startup baseCfg was never mutated in place.
	if baseCfg.Agents.Preferences["developer"].MaxTurns != nil {
		t.Fatal("startup cfgRef was mutated in place")
	}

	// 2. Subsequent runtime creation via newServeAgentRuntimeFactory sees updated preferences.
	factory := newServeAgentRuntimeFactory(serveAgentRuntimeOptions{
		flags:             serveRuntimeFixtureOptions(),
		cfg:               baseCfg,
		approval:          runapproval.ResolvedMode{Mode: tools.ModePrompt},
		approvalErrWriter: io.Discard,
	}, func() *serveServer { return srv })
	rt, err := factory(context.Background(), serveRuntimeRequest{Agent: "developer", RuntimeDir: t.TempDir()})
	if err != nil {
		t.Fatalf("newServeAgentRuntimeFactory: %v", err)
	}
	defer rt.Close()
	if rt.maxTurns != 17 || rt.search {
		t.Fatalf("subsequent runtime maxTurns=%d search=%v, want 17 and false", rt.maxTurns, rt.search)
	}

	// 3. Warm parent SpawnAgentRunner sees updated preferences immediately.
	spawned, err := spawnRunner.resolveSpawnAgent("developer")
	if err != nil {
		t.Fatalf("resolveSpawnAgent: %v", err)
	}
	if spawned.MaxTurns != 17 || spawned.Search || !reflect.DeepEqual(spawned.Tools.Enabled, []string{"read_file"}) || len(spawned.MCP) != 0 {
		t.Fatalf("warm spawn runner got stale definition: maxTurns=%d search=%v tools=%v mcp=%v", spawned.MaxTurns, spawned.Search, spawned.Tools.Enabled, spawned.MCP)
	}
	if !reflect.DeepEqual(spawned.AllowedModels, []string{"debug:default-model"}) {
		t.Fatalf("warm spawn runner lost allowed_models policy: %v", spawned.AllowedModels)
	}

	// 4. Web UI SSE event and agentChoices refresh fired.
	if _, seq, _ := srv.ensureEventBroker().Position(); seq != 1 {
		t.Fatalf("event sequence = %d, want 1", seq)
	}

	// 5. Catalog remains raw definitions without merged preference overrides.
	_, catalog := agentCatalogRequest(t, srv, http.MethodGet)
	foundDev := false
	for _, entry := range catalog.Agents {
		if entry.Name == "developer" {
			foundDev = true
			if entry.Source != "builtin" {
				t.Fatalf("catalog developer source = %q, want builtin", entry.Source)
			}
		}
	}
	if !foundDev {
		t.Fatal("developer missing from catalog")
	}

	// 6. Concurrent readers + live update remain race-free under -race.
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				cfg := srv.currentConfig()
				_, _ = appruntime.LoadAgent("developer", cfg)
				_, _ = spawnRunner.resolveSpawnAgent("developer")
			}
		}()
	}
	body, _ := json.Marshal(map[string]any{
		"op": "update", "name": "developer",
		"patch":    map[string]any{"max_turns": 25},
		"if_match": updated.Revision,
	})
	req := httptest.NewRequest(http.MethodPost, "/chat/admin/agents/preferences", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.httpHandler().ServeHTTP(rr, req)
	wg.Wait()
	if rr.Code != http.StatusOK {
		t.Fatalf("concurrent update failed: %d %s", rr.Code, rr.Body.String())
	}
}
