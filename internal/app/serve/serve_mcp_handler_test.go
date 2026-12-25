package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/app/serve/mcpweb"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	internalmcp "github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const runServeMCPHandlerTestServerEnv = mcptest.ChildEnv

type serveMCPGreetParams struct {
	Name string `json:"name"`
}

// newServeMCPHTTPTestServer starts an in-process Streamable HTTP MCP server
// exposing the same "greet" tool as mcptest's stdio subprocess, avoiding the
// ~100ms per-spawn cost of re-execing the test binary in policy/selection tests.
func newServeMCPHTTPTestServer(t *testing.T) internalmcp.ServerConfig {
	t.Helper()
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "serve-mcp-handler-test", Version: "v0.0.1"}, nil)
	sdkmcp.AddTool(server, &sdkmcp.Tool{Name: "greet", Description: "say hi"}, func(ctx context.Context, req *sdkmcp.CallToolRequest, args serveMCPGreetParams) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "hi " + args.Name}}}, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{Stateless: true})
	ts := httptest.NewServer(handler)
	t.Cleanup(func() {
		ts.CloseClientConnections()
		ts.Close()
	})
	return internalmcp.ServerConfig{Type: "http", URL: ts.URL}
}

func writeServeMCPConfig(t *testing.T, servers map[string]internalmcp.ServerConfig) {
	t.Helper()
	mcptest.WriteConfig(t, servers)
}

type serveMCPFakeTool struct {
	name string
}

func (t serveMCPFakeTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Description: "fake"}
}

func (t serveMCPFakeTool) Preview(args json.RawMessage) string { return "" }

func (t serveMCPFakeTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}

func newServeMCPHandlerTestServer(t *testing.T, store session.Store) (*serveServer, **serveRuntime) {
	t.Helper()
	var created *serveRuntime
	factory := func(ctx context.Context) (*serveRuntime, error) {
		provider := mockprovider.NewMockProvider("mock")
		engine := engine.NewEngine(provider, engine.NewToolRegistry())
		created = &serveRuntime{
			provider:     provider,
			providerKey:  "mock",
			engine:       engine,
			defaultModel: "mock-model",
			store:        store,
			yoloMode:     true,
		}
		created.Touch()
		return created, nil
	}
	mgr := newServeSessionManager(time.Minute, 10, factory)
	t.Cleanup(mgr.Close)
	return &serveServer{sessionMgr: mgr, store: store}, &created
}

func decodeServeMCPResponse(t *testing.T, rr *httptest.ResponseRecorder) mcpweb.SessionResponse {
	t.Helper()
	var resp mcpweb.SessionResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", rr.Body.String(), err)
	}
	return resp
}

func TestPromoteDraftMCPSelectionToReservedSession(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.Open(t, ":memory:")
	now := time.Now()
	draft := &session.Session{
		ID:        "draft_client_one",
		Provider:  "mock",
		Model:     "mock-model",
		Mode:      session.ModeChat,
		Origin:    session.OriginWeb,
		CreatedAt: now,
		UpdatedAt: now,
		MCP:       "github,chromium-devtools",
		Archived:  true,
		Status:    session.StatusActive,
	}
	must.NoErr(t, store.Create(ctx, draft), "Create draft")
	srv, _ := newServeMCPHandlerTestServer(t, store)

	must.NoErr(t, srv.promoteDraftMCPSelection(ctx, draft.ID, "session_reserved"), "promoteDraftMCPSelection")

	promoted, err := store.Get(ctx, "session_reserved")
	must.NoErr(t, err, "Get promoted session")
	if promoted == nil || promoted.MCP != draft.MCP || promoted.Archived {
		t.Fatalf("promoted session = %#v, want visible MCP %q", promoted, draft.MCP)
	}
	remaining, err := store.Get(ctx, draft.ID)
	must.NoErr(t, err, "Get draft after promotion")
	if remaining != nil {
		t.Fatalf("draft session still exists after promotion: %#v", remaining)
	}
}

func TestHandleSessionMCPGetListsConfiguredServers(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"filesystem": {Command: "term-llm-test-filesystem"},
	})
	srv, _ := newServeMCPHandlerTestServer(t, nil)

	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/sess_get/mcp", nil))

	webtest.Status(t, rr, http.StatusOK)
	resp := decodeServeMCPResponse(t, rr)
	if len(resp.Servers) != 1 {
		t.Fatalf("servers = %#v, want one", resp.Servers)
	}
	server := resp.Servers[0]
	if server.Name != "filesystem" || !server.Configured || server.Enabled || server.Status != string(internalmcp.StatusStopped) || server.Tools != 0 {
		t.Fatalf("server = %#v, want configured stopped filesystem", server)
	}
	if len(resp.Enabled) != 0 {
		t.Fatalf("enabled = %#v, want empty", resp.Enabled)
	}
}

func TestHandleSessionMCPGetListsConfiguredServersWhenRuntimeBusy(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"filesystem": {Command: "term-llm-test-filesystem"},
	})
	srv, _ := newServeMCPHandlerTestServer(t, nil)
	rt, err := srv.sessionMgr.GetOrCreate(context.Background(), "sess_busy_get")
	must.NoErr(t, err, "GetOrCreate")

	// Runtime setup and metadata operations can hold this lock even before a new
	// conversation has started. A read-only config listing must not claim that a
	// response is running or hide the configured servers.
	rt.mu.Lock()
	defer rt.mu.Unlock()

	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/sess_busy_get/mcp", nil))

	webtest.Status(t, rr, http.StatusOK)
	resp := decodeServeMCPResponse(t, rr)
	if len(resp.Servers) != 1 || resp.Servers[0].Name != "filesystem" || !resp.Servers[0].Configured {
		t.Fatalf("servers = %#v, want configured filesystem", resp.Servers)
	}
}

func TestHandleSessionMCPPatchStillRejectsBusyRuntime(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"filesystem": {Command: "term-llm-test-filesystem"},
	})
	srv, _ := newServeMCPHandlerTestServer(t, nil)
	rt, err := srv.sessionMgr.GetOrCreate(context.Background(), "sess_busy_patch")
	must.NoErr(t, err, "GetOrCreate")
	rt.mu.Lock()
	defer rt.mu.Unlock()

	req := webtest.JSON(http.MethodPatch, "/v1/sessions/sess_busy_patch/mcp", `{"enabled":["filesystem"]}`)
	rr := webtest.Serve(srv.handleSessionByID, req)

	if rr.Code != http.StatusConflict {
		t.Fatalf("status = %d body=%s, want conflict", rr.Code, rr.Body.String())
	}
}

func TestHandleSessionMCPPatchUnknownServerReturnsBadRequest(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"known": {Command: "term-llm-test-known"},
	})
	srv, _ := newServeMCPHandlerTestServer(t, nil)

	rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/sess_unknown/mcp", `{"enabled":["missing"]}`))

	webtest.Status(t, rr, http.StatusBadRequest)
	if !strings.Contains(rr.Body.String(), "missing") || !strings.Contains(rr.Body.String(), "not configured") {
		t.Fatalf("body = %s, want clear missing-server error", rr.Body.String())
	}
}

func TestHandleSessionMCPPatchEnablesServerAndRegistersTools(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"greeter": {
			Command: os.Args[0],
			Env: map[string]string{
				runServeMCPHandlerTestServerEnv: "1",
			},
		},
	})
	store := sessiontest.Open(t, ":memory:")
	srv, createdPtr := newServeMCPHandlerTestServer(t, store)

	rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/sess_enable/mcp", `{"enabled":["greeter"]}`))

	webtest.Status(t, rr, http.StatusOK)
	resp := decodeServeMCPResponse(t, rr)
	if len(resp.Enabled) != 1 || resp.Enabled[0] != "greeter" {
		t.Fatalf("enabled = %#v, want greeter", resp.Enabled)
	}
	if len(resp.Servers) != 1 || !resp.Servers[0].Enabled || resp.Servers[0].Status != string(internalmcp.StatusReady) || resp.Servers[0].Tools != 1 {
		t.Fatalf("servers = %#v, want ready greeter with one tool", resp.Servers)
	}
	rt := *createdPtr
	if rt == nil {
		t.Fatal("runtime was not created")
	}
	if _, ok := rt.engine.Tools().Get("greeter__greet"); !ok {
		t.Fatal("expected greeter__greet tool to be registered")
	}
	if rt.mcpSetting != "greeter" {
		t.Fatalf("mcpSetting = %q, want greeter", rt.mcpSetting)
	}
	stored, err := store.Get(context.Background(), "sess_enable")
	must.NoErr(t, err, "store Get")
	if stored == nil || stored.MCP != "greeter" {
		t.Fatalf("stored MCP = %#v, want greeter", stored)
	}
}

func TestRuntimeForRequestRestoresPersistedMCPSelection(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"greeter": newServeMCPHTTPTestServer(t),
	})
	store := sessiontest.Open(t, ":memory:")
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        "sess_resume_mcp",
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "greeter",
		Status:    session.StatusActive,
	}), "Create session")
	srv, _ := newServeMCPHandlerTestServer(t, store)

	rt, stateful, err := srv.runtimeForRequest(context.Background(), "sess_resume_mcp")
	must.NoErr(t, err, "runtimeForRequest")
	if !stateful {
		t.Fatal("runtimeForRequest stateful = false, want true")
	}
	if rt.mcpSetting != "greeter" {
		t.Fatalf("mcpSetting = %q, want greeter", rt.mcpSetting)
	}
	if _, ok := rt.engine.Tools().Get("greeter__greet"); !ok {
		t.Fatal("expected greeter__greet to be registered from persisted session MCP")
	}
}

func TestRuntimeForRequestContinuesWhenPersistedMCPFailsToStart(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"broken": {Command: "term-llm-test-missing-mcp-command"},
	})
	store := sessiontest.Open(t, ":memory:")
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        "sess_broken_mcp_run",
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "broken",
		Status:    session.StatusActive,
	}), "Create session")
	srv, _ := newServeMCPHandlerTestServer(t, store)

	rt, stateful, err := srv.runtimeForRequest(context.Background(), "sess_broken_mcp_run")
	must.NoErr(t, err, "runtimeForRequest returned error for failed MCP restore")
	if !stateful {
		t.Fatal("runtimeForRequest stateful = false, want true")
	}
	if rt.mcpSetting != "broken" {
		t.Fatalf("mcpSetting = %q, want persisted broken server", rt.mcpSetting)
	}
}

func TestHandleSessionMCPGetReturnsStateWhenPersistedServerFails(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"broken": {Command: "term-llm-test-missing-mcp-command"},
	})
	store := sessiontest.Open(t, ":memory:")
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        "sess_broken_mcp_modal",
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "broken",
		Status:    session.StatusActive,
	}), "Create session")
	srv, _ := newServeMCPHandlerTestServer(t, store)

	getRR := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/sess_broken_mcp_modal/mcp", nil))

	webtest.Status(t, getRR, http.StatusOK, "GET")
	resp := decodeServeMCPResponse(t, getRR)
	if len(resp.Enabled) != 1 || resp.Enabled[0] != "broken" {
		t.Fatalf("enabled = %#v, want persisted broken server", resp.Enabled)
	}
	if len(resp.Servers) != 1 || resp.Servers[0].Name != "broken" || !resp.Servers[0].Enabled || resp.Servers[0].Status != string(internalmcp.StatusFailed) || resp.Servers[0].Error == "" {
		t.Fatalf("servers = %#v, want enabled failed broken server", resp.Servers)
	}

	patchReq := webtest.JSON(http.MethodPatch, "/v1/sessions/sess_broken_mcp_modal/mcp", `{"enabled":[]}`)
	patchRR := webtest.Serve(srv.handleSessionByID, patchReq)
	webtest.Status(t, patchRR, http.StatusOK, "PATCH")
	stored, err := store.Get(context.Background(), "sess_broken_mcp_modal")
	must.NoErr(t, err, "store Get")
	if stored == nil || stored.MCP != "" {
		t.Fatalf("stored MCP = %#v, want empty after disabling failed server", stored)
	}
}

func TestHandleSessionStateReturnsPersistedMCPWhenRuntimeMissing(t *testing.T) {
	store := sessiontest.Open(t, ":memory:")
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        "sess_state_mcp",
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "greeter,filesystem",
		Status:    session.StatusActive,
	}), "Create session")
	srv := &serveServer{store: store}

	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/sess_state_mcp/state", nil))

	webtest.Status(t, rr, http.StatusOK)
	var resp map[string]any
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &resp), "decode response")
	enabled, ok := resp["mcp_enabled"].([]any)
	if !ok || len(enabled) != 2 || enabled[0] != "greeter" || enabled[1] != "filesystem" {
		t.Fatalf("mcp_enabled = %#v, want persisted servers", resp["mcp_enabled"])
	}
}

func TestHandleSessionMCPPatchDisablesAndPersists(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{
		"filesystem": {Command: "term-llm-test-filesystem"},
	})
	store := sessiontest.Open(t, ":memory:")
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        "sess_disable",
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "filesystem",
		Status:    session.StatusActive,
	}), "Create session")
	srv, createdPtr := newServeMCPHandlerTestServer(t, store)

	rt, err := srv.sessionMgr.GetOrCreate(context.Background(), "sess_disable")
	must.NoErr(t, err, "GetOrCreate")
	rt.engine.Tools().Register(internalmcp.NewCatalogMCPTool(rt.mcpManager, internalmcp.CatalogTool{Server: "filesystem", OriginalName: "read", Name: "filesystem__read"}))
	rt.mcpSetting = "filesystem"

	rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/sess_disable/mcp", `{"enabled":[]}`))

	webtest.Status(t, rr, http.StatusOK)
	rt = *createdPtr
	if _, ok := rt.engine.Tools().Get("filesystem__read"); ok {
		t.Fatal("filesystem__read tool remained registered after disabling filesystem")
	}
	if rt.mcpSetting != "" {
		t.Fatalf("mcpSetting = %q, want empty", rt.mcpSetting)
	}
	stored, err := store.Get(context.Background(), "sess_disable")
	must.NoErr(t, err, "store Get")
	if stored == nil || stored.MCP != "" {
		t.Fatalf("stored MCP = %#v, want empty", stored)
	}
}

func TestHandleSessionMCPPatchDoesNotSkipPersistedHistoryLoad(t *testing.T) {
	writeServeMCPConfig(t, map[string]internalmcp.ServerConfig{})
	store := sessiontest.Open(t, ":memory:")
	const sessionID = "sess_mcp_patch_history"
	must.NoErr(t, store.Create(context.Background(), &session.Session{
		ID:        sessionID,
		Provider:  "mock",
		Model:     "mock-model",
		CreatedAt: time.Now(),
		UpdatedAt: time.Now(),
		MCP:       "filesystem",
		Status:    session.StatusActive,
	}), "Create session")
	must.NoErr(t, store.ReplaceMessages(context.Background(), sessionID, []session.Message{
		*session.NewMessage(sessionID, core.UserText("old question"), -1),
		*session.NewMessage(sessionID, core.AssistantText("old answer"), -1),
	}), "seed ReplaceMessages")
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("new answer")
	mgr := newServeSessionManager(time.Minute, 10, func(ctx context.Context) (*serveRuntime, error) {
		rt := &serveRuntime{
			provider:     provider,
			providerKey:  "mock",
			engine:       engine.NewEngine(provider, engine.NewToolRegistry()),
			defaultModel: "mock-model",
			store:        store,
		}
		rt.Touch()
		return rt, nil
	})
	defer mgr.Close()
	srv := &serveServer{sessionMgr: mgr, store: store}

	patchRR := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/"+sessionID+"/mcp", `{"enabled":[]}`))
	webtest.Status(t, patchRR, http.StatusOK, "PATCH")

	seed, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	must.NoErr(t, err, "seed GetMessages")
	previousID := durableResponseIDForMessageID(seed[len(seed)-1].ID)
	body := `{"input":"new question","previous_response_id":"` + previousID + `"}`
	respReq := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body))
	respReq.Header.Set("session_id", sessionID)
	respReq.Header.Set("Content-Type", "application/json")
	respRR := webtest.Serve(srv.handleResponses, respReq)
	webtest.Status(t, respRR, http.StatusOK)

	msgs, err := store.GetMessages(context.Background(), sessionID, 0, 0)
	must.NoErr(t, err, "GetMessages")
	if len(msgs) != 4 {
		t.Fatalf("stored message count = %d, want 4 appended messages", len(msgs))
	}
	want := []struct {
		role core.Role
		text string
	}{
		{core.RoleUser, "old question"},
		{core.RoleAssistant, "old answer"},
		{core.RoleUser, "new question"},
		{core.RoleAssistant, "new answer"},
	}
	for i, w := range want {
		if msgs[i].Role != w.role || msgs[i].TextContent != w.text {
			t.Fatalf("message[%d] = (%s, %q), want (%s, %q)", i, msgs[i].Role, msgs[i].TextContent, w.role, w.text)
		}
	}
	if len(provider.Requests) != 1 || len(provider.Requests[0].Messages) != 3 {
		t.Fatalf("provider requests = %#v, want one request with persisted history", provider.Requests)
	}
}

func TestEnsureMCPManagerRetriesPlannerSetupAfterFailure(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	provider := mockprovider.NewMockProvider("serve-planner-order")
	rt := &serveRuntime{
		provider:      provider,
		engine:        engine.NewEngine(provider, nil),
		toolDiscovery: config.ToolDiscoveryConfig{Mode: "invalid"},
	}

	rt.mu.Lock()
	err := rt.ensureMCPManagerLocked()
	rt.mu.Unlock()
	if err == nil || !strings.Contains(err.Error(), "invalid tool discovery mode") {
		t.Fatalf("first setup error = %v, want invalid planner mode", err)
	}
	if rt.mcpManager != nil {
		t.Fatal("failed planner setup permanently published an unplanned MCP manager")
	}

	rt.toolDiscovery = config.ToolDiscoveryConfig{Mode: "deferred"}
	rt.mu.Lock()
	err = rt.ensureMCPManagerLocked()
	rt.mu.Unlock()
	must.NoErr(t, err, "retry setup failed")
	if rt.mcpManager == nil {
		t.Fatal("successful retry did not publish MCP manager")
	}
	if _, ok := rt.engine.ToolDiscoveryDiagnostics("serve"); !ok {
		t.Fatal("successful retry did not attach the discovery planner")
	}
}

func TestHandleSessionMCPPatchKeepsAuthRequiredSelection(t *testing.T) {
	for _, mixed := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%v", mixed), func(t *testing.T) {
			var requests atomic.Int32
			protected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer protected.Close()
			servers := map[string]internalmcp.ServerConfig{"protected": {URL: protected.URL}}
			selection := []string{"protected"}
			if mixed {
				servers["greeter"] = newServeMCPHTTPTestServer(t)
				selection = []string{"greeter", "protected"}
			}
			writeServeMCPConfig(t, servers)
			store := sessiontest.Open(t, ":memory:")
			srv, created := newServeMCPHandlerTestServer(t, store)
			body, err := json.Marshal(serveMCPSelectionRequest{Enabled: selection})
			must.NoErr(t, err)
			rr := webtest.Serve(srv.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/sess_auth_required/mcp", string(body)))
			webtest.Status(t, rr, http.StatusOK)
			resp := decodeServeMCPResponse(t, rr)
			if !reflect.DeepEqual(resp.Enabled, selection) {
				t.Fatalf("enabled = %v, want %v", resp.Enabled, selection)
			}
			var authView *mcpweb.ServerView
			for i := range resp.Servers {
				if resp.Servers[i].Name == "protected" {
					authView = &resp.Servers[i]
				}
			}
			if authView == nil || !authView.Enabled || authView.Status != string(internalmcp.StatusAuthRequired) || !authView.CanSignIn || authView.AuthState != "signed_out" || authView.Tools != 0 {
				t.Fatalf("auth-required server view = %#v", authView)
			}
			rt := *created
			if rt == nil || rt.mcpSetting != strings.Join(selection, ",") {
				t.Fatalf("runtime selection = %#v", rt)
			}
			persisted, err := store.Get(t.Context(), "sess_auth_required")
			must.NoErr(t, err)
			if persisted == nil || persisted.MCP != rt.mcpSetting {
				t.Fatalf("persisted selection = %#v", persisted)
			}
			if !rt.mcpSelectionReadyLocked(selection) {
				t.Fatal("auth-required selection is not settled")
			}
			before := requests.Load()
			must.NoErr(t, srv.ensureRuntimeMCPForSession(t.Context(), "sess_auth_required", rt))
			if got := requests.Load(); got != before {
				t.Fatalf("settled selection retried connection: requests %d -> %d", before, got)
			}
			if mixed {
				tool, ok := rt.engine.Tools().Get("greeter__greet")
				if !ok {
					t.Fatal("ready server's tool is not registered")
				}
				must.NoErr(t, must.ErrOf(tool.Execute(t.Context(), json.RawMessage(`{"name":"test"}`))), "ready server tool call")
			}
			// An old registry entry must not survive re-registering a server
			// whose connection settled without a usable grant.
			rt.engine.RegisterTool(internalmcp.NewCatalogMCPTool(rt.mcpManager, internalmcp.CatalogTool{Server: "protected", OriginalName: "stale", Name: "protected__stale"}))
			rt.registerMCPToolsForServersLocked(selection)
			if _, ok := rt.engine.Tools().Get("protected__stale"); ok {
				t.Fatal("auth-required server retained stale tools")
			}
		})
	}
}
