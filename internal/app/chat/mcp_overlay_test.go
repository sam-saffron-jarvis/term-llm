package chat

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestChatOverlayLaunchAutoSelectAndSessionSwitchCatalogue(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Chdir(t.TempDir())

	srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "chat-overlay", Version: "1"}, nil)
	sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "ping"}, func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{}, nil, nil
	})
	endpoint := httptest.NewServer(sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return srv }, &sdkmcp.StreamableHTTPOptions{Stateless: true}))
	defer endpoint.Close()

	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{"global_srv": {URL: endpoint.URL}})
	root := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	must.NoErr(t, os.WriteFile(filepath.Join(root, "config.yaml"), []byte("default_provider: debug\nproviders: {debug: {model: fast}}\nsessions: {enabled: true}\nskills: {enabled: false}\nchat: {terminal_title: off}\n"), 0o600))

	overlayPath := filepath.Join(t.TempDir(), ".mcp.json")
	data, err := json.Marshal(map[string]any{
		"mcpServers": map[string]mcp.ServerConfig{
			"ov_srv": {URL: endpoint.URL},
		},
	})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(overlayPath, data, 0o600))

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	otherSess := &session.Session{
		ID:          session.NewID(),
		Provider:    "debug",
		ProviderKey: "debug",
		Model:       "fast",
		Mode:        session.ModeChat,
		MCP:         "global_srv",
	}
	must.NoErr(t, store.Create(context.Background(), otherSess))
	store.Close()

	r := testInvocation()
	var warnings bytes.Buffer
	r.deps.Stderr = &warnings
	r.opts.MCPConfigs = []string{overlayPath}
	r.deps.SessionStore.DBPath = dbPath
	r.deps.MemoryPaths.DBPath = filepath.Join(t.TempDir(), "memory.db")
	r.deps.LoadConfig, r.deps.CreateDebugLogger = bootstrap.LoadConfigWithSetup, bootstrap.CreateDebugLogger
	r.deps.StdoutIsTerminal = func() bool { return false }
	r.deps.ResolveApproval = func(cfg *config.Config, persisted *session.SessionApprovalMode, carried *tools.ApprovalMode, _ string) (approval.ResolvedMode, error) {
		return approval.Resolve(approval.ResolutionInput{Surface: approval.SurfaceChat, Config: cfg, Session: persisted, CLI: carried})
	}

	var loadedManager *mcp.Manager
	r.deps.LoadMCPConfig = func(manager *mcp.Manager) error {
		loadedManager = manager
		return manager.LoadConfig()
	}

	// Launch session: overlay server is auto-selected, but not persisted to session.
	rt1, err := r.buildChatSessionRuntime(context.Background(), chatSessionLaunch{}, nil)
	must.NoErr(t, err, "launch buildChatSessionRuntime")
	defer rt1.cleanupResources()
	if got := loadedManager.EnabledServers(); !reflect.DeepEqual(got, []string{"ov_srv"}) {
		t.Fatalf("launch EnabledServers = %v, want [ov_srv]", got)
	}

	// Session switch: overlay stays in catalogue, but only target session's selection starts.
	rt2, err := r.buildChatSessionRuntime(context.Background(), chatSessionLaunch{
		resumeRequested:       true,
		resumeID:              otherSess.ID,
		skipOverlayAutoSelect: true,
	}, nil)
	must.NoErr(t, err, "switch buildChatSessionRuntime")
	defer rt2.cleanupResources()
	if got := loadedManager.AvailableServers(); !reflect.DeepEqual(got, []string{"global_srv", "ov_srv"}) {
		t.Fatalf("switched AvailableServers = %v, want [global_srv ov_srv]", got)
	}
	if got := loadedManager.EnabledServers(); !reflect.DeepEqual(got, []string{"global_srv"}) {
		t.Fatalf("switched EnabledServers = %v, want [global_srv]", got)
	}

	// Fresh /new or /clear switch: the TUI stores the session without overlay
	// names and carries the active overlay servers, which start again.
	store, err = session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	freshSess := &session.Session{ID: session.NewID(), Provider: "debug", ProviderKey: "debug", Model: "fast", Mode: session.ModeChat}
	must.NoErr(t, store.Create(context.Background(), freshSess))
	store.Close()
	rt3, err := r.buildChatSessionRuntime(context.Background(), chatSessionLaunch{
		resumeRequested:       true,
		resumeID:              freshSess.ID,
		skipOverlayAutoSelect: true,
		carryOverlayMCP:       []string{"ov_srv"},
	}, nil)
	must.NoErr(t, err, "fresh switch buildChatSessionRuntime")
	defer rt3.cleanupResources()
	if got := loadedManager.EnabledServers(); !reflect.DeepEqual(got, []string{"ov_srv"}) {
		t.Fatalf("fresh switch EnabledServers = %v, want [ov_srv]", got)
	}
	stored, err := rt3.store.Get(context.Background(), freshSess.ID)
	must.NoErr(t, err)
	if stored.MCP != "" {
		t.Fatalf("fresh switch stored MCP = %q, want empty (overlay never persisted)", stored.MCP)
	}
}
