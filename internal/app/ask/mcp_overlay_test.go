package ask

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestMain(m *testing.M) {
	mcptest.RunIfChild()
	os.Exit(m.Run())
}

func mcptestStdioServer(t *testing.T) mcp.ServerConfig {
	t.Helper()
	exe, err := os.Executable()
	must.NoErr(t, err, "os.Executable")
	return mcp.ServerConfig{
		Command: exe,
		Env:     map[string]string{mcptest.ChildEnv: "1"},
	}
}

func writeAskOverlayFile(t *testing.T, servers map[string]mcp.ServerConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), ".mcp.json")
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(path, data, 0o600))
	return path
}

func hasToolSpec(specs []core.ToolSpec, name string) bool {
	for _, s := range specs {
		if s.Name == name {
			return true
		}
	}
	return false
}

func TestAskMCPOverlayStartsTestServerAndExposesTools(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{})
	root := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	mcpJSONPath := filepath.Join(root, "mcp.json")
	beforeMCPJSON, err := os.ReadFile(mcpJSONPath)
	must.NoErr(t, err)

	db := seedAskSessionDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	cfgYAML := fmt.Sprintf("default_provider: mock\nproviders: {mock: {model: mock-model}}\nsessions: {enabled: true, path: %q}\nskills: {enabled: false}\n", db)
	must.NoErr(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte(cfgYAML), 0o600))

	overlayPath := writeAskOverlayFile(t, map[string]mcp.ServerConfig{
		"demo": mcptestStdioServer(t),
	})

	provider := mockprovider.NewMockProvider("mock").
		AddToolCall("call-1", "demo__greet", map[string]any{"name": "world"}).
		AddTextResponse("greeted successfully")

	var stdout, stderr bytes.Buffer
	deps := testDependencies(&stdout, &stderr)
	deps.SessionStore.DBPath = db
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }

	opts := Options{
		Text:       true,
		Porcelain:  true,
		MaxTurns:   5,
		MCPConfigs: []string{overlayPath},
	}
	if err := Run(context.Background(), []string{"say hi"}, opts, deps); err != nil {
		t.Fatalf("ask.Run failed: %v\nstderr:\n%s", err, stderr.String())
	}

	reqs := provider.RecordedRequests()
	if len(reqs) != 2 {
		t.Fatalf("recorded requests = %d, want 2", len(reqs))
	}
	if !hasToolSpec(reqs[0].Tools, "demo__greet") {
		t.Fatalf("overlay tool demo__greet not exposed in request tools: %+v", reqs[0].Tools)
	}

	// Verify the tool actually ran against the real mcptest subprocess.
	foundToolResult := false
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Parts {
			if part.ToolResult != nil && strings.Contains(part.ToolResult.Content, "hi world") {
				foundToolResult = true
			}
		}
	}
	if !foundToolResult {
		t.Fatalf("second request did not contain tool result 'hi world': %+v", reqs[1].Messages)
	}

	// Verify no overlay name was persisted to the session store.
	store := sessiontest.Open(t, db)
	summaries, err := store.List(context.Background(), session.ListOptions{Limit: 5})
	if err != nil || len(summaries) == 0 {
		t.Fatalf("store.List = %v, %v", summaries, err)
	}
	saved, err := store.Get(context.Background(), summaries[0].ID)
	must.NoErr(t, err)
	if saved.MCP != "" {
		t.Fatalf("persisted session MCP = %q, want empty (no overlay names)", saved.MCP)
	}

	// Verify global mcp.json was untouched.
	afterMCPJSON, err := os.ReadFile(mcpJSONPath)
	must.NoErr(t, err)
	if !bytes.Equal(beforeMCPJSON, afterMCPJSON) {
		t.Fatalf("global mcp.json changed")
	}
}

func TestAskMCPOverlayResumeRestoresPriorSelectionWithoutOverlayNames(t *testing.T) {
	for _, strict := range []bool{false, true} {
		mode := "non-strict"
		if strict {
			mode = "strict"
		}
		t.Run(mode, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_DATA_HOME", t.TempDir())
			t.Chdir(t.TempDir())

			mcptest.WriteConfig(t, map[string]mcp.ServerConfig{
				"global_srv": mcptestStdioServer(t),
			})
			root := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
			db := seedAskSessionDB(t, filepath.Join(t.TempDir(), "sessions.db"))
			cfgYAML := fmt.Sprintf("default_provider: mock\nproviders: {mock: {model: mock-model}}\nsessions: {enabled: true, path: %q}\nskills: {enabled: false}\n", db)
			must.NoErr(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte(cfgYAML), 0o600))

			store := sessiontest.Open(t, db)
			sess := &session.Session{
				ID:          session.NewID(),
				MCP:         "global_srv",
				Provider:    "mock",
				ProviderKey: "mock",
				Model:       "mock-model",
				Mode:        session.ModeAsk,
			}
			must.NoErr(t, store.Create(context.Background(), sess))

			overlayPath := writeAskOverlayFile(t, map[string]mcp.ServerConfig{
				"ov_srv": mcptestStdioServer(t),
			})

			// Run 1: resume WITH --mcp-config (and optional --strict-mcp-config).
			p1 := mockprovider.NewMockProvider("mock").AddTextResponse("turn1")
			var out1, err1 bytes.Buffer
			deps1 := testDependencies(&out1, &err1)
			deps1.SessionStore.DBPath = db
			deps1.NewProvider = func(*config.Config, bool) (core.Provider, error) { return p1, nil }

			opts1 := Options{
				Text:            true,
				Porcelain:       true,
				MaxTurns:        5,
				Resume:          sess.ID,
				MCPConfigs:      []string{overlayPath},
				StrictMCPConfig: strict,
				Changed:         FlagState{Resume: true},
			}
			if err := Run(context.Background(), []string{"first"}, opts1, deps1); err != nil {
				t.Fatalf("resume with overlay failed: %v\nstderr:\n%s", err, err1.String())
			}

			reqs1 := p1.RecordedRequests()
			if len(reqs1) != 1 {
				t.Fatalf("run 1 requests = %d, want 1", len(reqs1))
			}
			if !hasToolSpec(reqs1[0].Tools, "ov_srv__greet") {
				t.Fatalf("run 1 missing overlay tool: %+v", reqs1[0].Tools)
			}
			if strict && hasToolSpec(reqs1[0].Tools, "global_srv__greet") {
				t.Fatal("strict run 1 must not start global_srv")
			}
			if !strict && !hasToolSpec(reqs1[0].Tools, "global_srv__greet") {
				t.Fatal("non-strict run 1 should keep resumed global_srv alongside overlay")
			}

			// Stored session must retain prior selection with zero overlay names.
			savedAfter1, err := store.Get(context.Background(), sess.ID)
			must.NoErr(t, err)
			if savedAfter1.MCP != "global_srv" {
				t.Fatalf("stored MCP after overlay resume = %q, want global_srv", savedAfter1.MCP)
			}

			// Run 2: resume WITHOUT --mcp-config; prior selection is restored cleanly.
			p2 := mockprovider.NewMockProvider("mock").AddTextResponse("turn2")
			var out2, err2 bytes.Buffer
			deps2 := testDependencies(&out2, &err2)
			deps2.SessionStore.DBPath = db
			deps2.NewProvider = func(*config.Config, bool) (core.Provider, error) { return p2, nil }

			opts2 := Options{
				Text:      true,
				Porcelain: true,
				MaxTurns:  5,
				Resume:    sess.ID,
				Changed:   FlagState{Resume: true},
			}
			if err := Run(context.Background(), []string{"second"}, opts2, deps2); err != nil {
				t.Fatalf("resume without overlay failed: %v\nstderr:\n%s", err, err2.String())
			}
			reqs2 := p2.RecordedRequests()
			if len(reqs2) != 1 {
				t.Fatalf("run 2 requests = %d, want 1", len(reqs2))
			}
			if !hasToolSpec(reqs2[0].Tools, "global_srv__greet") {
				t.Fatal("run 2 did not restore global_srv")
			}
			if hasToolSpec(reqs2[0].Tools, "ov_srv__greet") {
				t.Fatal("run 2 leaked overlay server")
			}
		})
	}
}

func TestAskMCPOverlayParseErrorAbortsBeforeProvider(t *testing.T) {
	var out, errBuf bytes.Buffer
	deps := testDependencies(&out, &errBuf)
	deps.LoadConfig = func() (*config.Config, error) {
		t.Fatal("LoadConfig must not run after overlay parse error")
		return nil, nil
	}
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) {
		t.Fatal("NewProvider must not run after overlay parse error")
		return nil, nil
	}
	err := Run(context.Background(), []string{"hello"}, Options{
		Text:       true,
		MCPConfigs: []string{`{"mcpServers":{"bad":{"type":"sse","url":"https://example.com"}}}`},
	}, deps)
	if err == nil || !strings.Contains(err.Error(), "sse") {
		t.Fatalf("expected sse parse error, got %v", err)
	}
}
