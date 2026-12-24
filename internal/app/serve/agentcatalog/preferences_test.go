package agentcatalog

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
)

func postPreferences(t *testing.T, h http.HandlerFunc, body string, wantStatus int) []byte {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/admin/agents/preferences", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	h(rr, req)
	if rr.Code != wantStatus || !strings.Contains(rr.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("status=%d headers=%v body=%s; want %d and no-store", rr.Code, rr.Header(), rr.Body.String(), wantStatus)
	}
	return rr.Body.Bytes()
}

func TestPreferencesHandlerReadUserAndBuiltinWriteBuiltinOnly(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	external := t.TempDir()

	// Create user agent, shadowed builtin, and search-path agent.
	userDir := filepath.Join(home, "term-llm", "agents")
	for _, spec := range []struct{ root, name string }{
		{userDir, "ada"},
		{userDir, "codebase"}, // shadows builtin codebase
		{external, "ext-agent"},
	} {
		dir := filepath.Join(spec.root, spec.name)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: "+spec.name+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfgPath := filepath.Join(home, "term-llm", "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("agents:\n  preferences:\n    ada:\n      model: user-pref-model\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &config.Config{Agents: config.AgentsConfig{UseBuiltin: true, SearchPaths: []string{external}}}
	h := PreferencesHandlerFor(&appruntime.LiveConfig{}, cfg, nil)

	// Read user agent preferences succeeds.
	var adaSnap config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postPreferences(t, h, `{"op":"read","name":"ada"}`, http.StatusOK), &adaSnap); err != nil {
		t.Fatal(err)
	}
	if adaSnap.Values.Model == nil || *adaSnap.Values.Model != "user-pref-model" || adaSnap.Revision == "" {
		t.Fatalf("ada snapshot = %+v", adaSnap)
	}

	// Read builtin agent preferences succeeds.
	var devSnap config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postPreferences(t, h, `{"op":"read","name":"developer"}`, http.StatusOK), &devSnap); err != nil {
		t.Fatal(err)
	}
	if devSnap.Revision == "" {
		t.Fatal("missing developer revision")
	}

	// Non-builtin writes (user, shadowed builtin, search-path) are rejected with 409 read_only.
	for _, tc := range []struct {
		name string
		rev  string
	}{
		{"ada", adaSnap.Revision},
		{"codebase", devSnap.Revision},
		{"ext-agent", devSnap.Revision},
	} {
		body := postPreferences(t, h, `{"op":"update","name":"`+tc.name+`","patch":{"model":"x"},"if_match":"`+tc.rev+`"}`, http.StatusConflict)
		if !strings.Contains(string(body), `"read_only"`) {
			t.Fatalf("non-builtin %s write body = %s, want read_only", tc.name, body)
		}
	}

	// Builtin write succeeds and preserves explicit mcp: [].
	updatedRaw := postPreferences(t, h,
		`{"op":"update","name":"developer","patch":{"provider":"chatgpt","model":"gpt-5","max_turns":15,"search":false,"tools_enabled":["read_file","grep"],"mcp":[],"spawn_allowed_agents":["reviewer"]},"if_match":"`+devSnap.Revision+`"}`,
		http.StatusOK,
	)
	if !strings.Contains(string(updatedRaw), `"mcp":[]`) || !strings.Contains(string(updatedRaw), `"search":false`) {
		t.Fatalf("wire response dropped empty mcp or false search: %s", updatedRaw)
	}
	var updated config.AgentPreferencesSnapshot
	if err := json.Unmarshal(updatedRaw, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Revision == devSnap.Revision {
		t.Fatal("revision did not advance")
	}

	// Stale revision fails with 409 conflict.
	conflictRaw := postPreferences(t, h, `{"op":"update","name":"developer","patch":{"model":"other"},"if_match":"`+devSnap.Revision+`"}`, http.StatusConflict)
	if !strings.Contains(string(conflictRaw), `"conflict"`) {
		t.Fatalf("conflict response = %s", conflictRaw)
	}

	// Unknown agent -> 404.
	postPreferences(t, h, `{"op":"read","name":"does-not-exist"}`, http.StatusNotFound)
}

func TestPreferencesHandlerValidationAndNoSecretLeakage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	cfg := &config.Config{Agents: config.AgentsConfig{UseBuiltin: true}}
	h := PreferencesHandlerFor(&appruntime.LiveConfig{}, cfg, nil)

	var devSnap config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postPreferences(t, h, `{"op":"read","name":"developer"}`, http.StatusOK), &devSnap); err != nil {
		t.Fatal(err)
	}
	rev := devSnap.Revision

	badRequests := []string{
		`{"op":"unknown","name":"developer"}`,
		`{"op":"read","name":"../escape"}`,
		`{"op":"read","name":"developer","patch":{}}`,
		`{"op":"read","name":"developer","if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":null,"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{}}`,
		`{"op":"update","name":"developer","patch":{"allowed_models":["debug:*"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"shell_allow":["*"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"shell_auto_run":true},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"spawn_max_parallel":10},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"provider":""},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"provider":"chatgpt:gpt-5"},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"provider":"bad space"},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"model":"bad space"},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"max_turns":0},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"max_turns":10001},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"max_turns":1.5},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"max_turns":"10"},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"search":"true"},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"tools_enabled":[]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"tools_enabled":["unknown_tool"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"tools_enabled":["live_switch_session"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"tools_enabled":["read_file","read_file"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"tools_enabled":["read_file"],"tools_disabled":["shell"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"mcp":[null]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"mcp":[""]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"mcp":["a","a"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"spawn_allowed_agents":[]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"spawn_allowed_agents":["../escape"]},"if_match":"` + rev + `"}`,
		`{"op":"update","name":"developer","patch":{"model":"a","model":"b"},"if_match":"` + rev + `"}`,
	}
	for _, body := range badRequests {
		postPreferences(t, h, body, http.StatusBadRequest)
	}

	// Corrupt config.yaml with a secret must return a generic 500 without leaking secret or path.
	cfgDir := filepath.Join(home, "term-llm")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := "sk-super-secret-do-not-leak-99999"
	if err := os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte("providers: [\n  api_key: "+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	errBody := string(postPreferences(t, h, `{"op":"read","name":"developer"}`, http.StatusInternalServerError))
	if strings.Contains(errBody, secret) || strings.Contains(errBody, home) {
		t.Fatalf("error leaked secret or path: %s", errBody)
	}
}

func TestPreferencesHandlerConcurrentUpdatesRaceFree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	cfg := &config.Config{Agents: config.AgentsConfig{UseBuiltin: true}}
	h := PreferencesHandlerFor(&appruntime.LiveConfig{}, cfg, nil)

	var snap config.AgentPreferencesSnapshot
	if err := json.Unmarshal(postPreferences(t, h, `{"op":"read","name":"developer"}`, http.StatusOK), &snap); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	codes := make(chan int, 2)
	for _, m := range []string{"m1", "m2"} {
		wg.Add(1)
		go func(model string) {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/admin/agents/preferences", strings.NewReader(
				`{"op":"update","name":"developer","patch":{"model":"`+model+`"},"if_match":"`+snap.Revision+`"}`,
			))
			req.Header.Set("Content-Type", "application/json")
			rr := httptest.NewRecorder()
			h(rr, req)
			codes <- rr.Code
		}(m)
	}
	wg.Wait()
	close(codes)

	okCount, conflictCount := 0, 0
	for code := range codes {
		switch code {
		case http.StatusOK:
			okCount++
		case http.StatusConflict:
			conflictCount++
		default:
			t.Fatalf("unexpected HTTP status %d", code)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("concurrent HTTP updates: 200=%d 409=%d, want 1 and 1", okCount, conflictCount)
	}
}

func TestPreferencesHandlerDivergentLiveConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	dir := filepath.Join(home, "term-llm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.yaml")
	const disk = "agents:\n  preferences:\n    developer:\n      search: false\n"
	if err := os.WriteFile(path, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}
	search := true
	base := &config.Config{Agents: config.AgentsConfig{UseBuiltin: true, Preferences: map[string]config.AgentPreference{
		"developer": {Search: &search, ToolsDisabled: []string{"shell"}},
	}}}
	var live appruntime.LiveConfig
	changes := 0
	h := PreferencesHandlerFor(&live, base, func(string) { changes++ })
	snapshot, err := config.ReadAgentPreferences("developer")
	if err != nil {
		t.Fatal(err)
	}
	patch := func(body string, status int) {
		postPreferences(t, h, `{"op":"update","name":"developer","patch":`+body+`,"if_match":"`+snapshot.Revision+`"}`, status)
	}
	// The disk already matches. The first save must still invalidate warm
	// runtimes, while repeating the same save is a true no-op.
	patch(`{"search":false}`, http.StatusOK)
	patch(`{"search":false}`, http.StatusOK)
	pref := live.Current(base).Agents.Preferences["developer"]
	if pref.Search == nil || *pref.Search || !search || changes != 1 {
		t.Errorf("live search was not reconciled exactly once: %+v, changes=%d", pref, changes)
	}
	// Disk permits this switch, but keeping the active deny-list would leave
	// both tool modes enabled. Reject before writing either copy.
	patch(`{"tools_enabled":["read_file"]}`, http.StatusBadRequest)
	if got, err := os.ReadFile(path); err != nil || string(got) != disk || changes != 1 {
		t.Fatalf("unexpected write: %q, %v, changes=%d", got, err, changes)
	}
	patch(`{"tools_disabled":null,"tools_enabled":["read_file"]}`, http.StatusOK)
	pref = live.Current(base).Agents.Preferences["developer"]
	if len(pref.ToolsDisabled) != 0 || len(pref.ToolsEnabled) != 1 || changes != 2 {
		t.Fatalf("explicit tool switch failed: %+v, changes=%d", pref, changes)
	}
}
