package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func configureChatGPTBackendRoutes(t *testing.T, s *Service, upURL string, allow []string) string {
	t.Helper()
	primary := Route{
		Name:        "chatgpt",
		Provider:    "chatgpt",
		Profile:     "chatgpt",
		LocalPrefix: "/chatgpt/",
		Upstream:    upURL + "/backend-api/codex",
		Enabled:     true,
		Account:     "account",
		CallerAuth:  Auth{Header: "Authorization", Prefix: "Bearer "},
		Allow:       []string{"POST /responses"},
	}
	backend := Route{
		Name:        "chatgpt-backend",
		Provider:    "chatgpt",
		Profile:     "chatgpt-backend",
		LocalPrefix: "/chatgpt-backend/",
		Upstream:    upURL + "/backend-api",
		Enabled:     true,
		Account:     "account",
		CallerAuth:  Auth{Header: "Authorization", Prefix: "Bearer "},
		Allow:       allow,
	}
	configure(t, s, Config{Routes: []Route{primary, backend}}, nil)
	must.NoErr(t, s.validateAccounts(s.snap))
	return caller(t, s, "chatgpt-backend")
}

func TestChatGPTSoundMCPProxyAllowsScopedCallsAndRebuildsEnvelope(t *testing.T) {
	var upstreamCalls atomic.Int32
	var gotBodies []string
	var gotHeaders []http.Header

	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		body, _ := io.ReadAll(r.Body)
		gotBodies = append(gotBodies, string(body))
		gotHeaders = append(gotHeaders, r.Header.Clone())
		if r.Method != http.MethodPost || r.URL.Path != "/backend-api/ps/mcp" {
			t.Errorf("unexpected upstream request %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer synthetic-old-access" || r.Header.Get("ChatGPT-Account-ID") != "synthetic-account-id" {
			t.Errorf("missing trusted account substitution: %v", r.Header)
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"content":[]}}`)
	}))
	defer up.Close()

	s := testService(t)
	testAccount(t, s, "chatgpt", up, false)
	token := configureChatGPTBackendRoutes(t, s, up.URL, []string{"POST /ps/mcp", "GET /wham/usage"})

	genBody := `{
		"jsonrpc": "2.0",
		"id": 1,
		"method": "tools/call",
		"params": {
			"name": "sound.generate_audio",
			"arguments": {
				"caption": {"description": "  warm rhodes loop  "},
				"seconds": 2.5,
				"seed": 42,
				"sections": [
					{"label": "intro", "description": "soft chords", "start": 0, "end": 1.25},
					{"description": "vinyl crackle", "throughout": true}
				]
			}
		}
	}`
	req := httptest.NewRequest(http.MethodPost, "/chatgpt-backend/ps/mcp", strings.NewReader(genBody))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Session-Id", "caller-controlled-session")
	req.Header.Set("X-OpenAI-Routing", "evil")
	req.Header.Set("X-ChatGPT-Route", "evil")
	webtest.Status(t, webtest.Serve(s.ServeHTTP, req), http.StatusOK)

	pollBody := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef0123456789abcdef"}}}`
	req2 := httptest.NewRequest(http.MethodPost, "/chatgpt-backend/ps/mcp", strings.NewReader(pollBody))
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("Content-Type", "application/json")
	webtest.Status(t, webtest.Serve(s.ServeHTTP, req2), http.StatusOK)

	if upstreamCalls.Load() != 2 {
		t.Fatalf("upstream calls = %d, want 2", upstreamCalls.Load())
	}
	if gotHeaders[0].Get("Mcp-Session-Id") != "" || gotHeaders[0].Get("X-OpenAI-Routing") != "" || gotHeaders[0].Get("X-ChatGPT-Route") != "" {
		t.Fatalf("caller MCP/routing headers were not stripped: %v", gotHeaders[0])
	}
	if gotHeaders[0].Get("Content-Type") != "application/json" {
		t.Fatalf("content-type = %q, want application/json", gotHeaders[0].Get("Content-Type"))
	}
	var rebuilt map[string]any
	must.NoErr(t, json.Unmarshal([]byte(gotBodies[0]), &rebuilt))
	params := rebuilt["params"].(map[string]any)
	args := params["arguments"].(map[string]any)
	if params["name"] != "sound.generate_audio" || args["seconds"].(float64) != 2.5 || args["seed"].(float64) != 42 {
		t.Fatalf("unexpected rebuilt envelope: %s", gotBodies[0])
	}
	if caption := args["caption"].(map[string]any); caption["description"] != "warm rhodes loop" {
		t.Fatalf("caption not rebuilt cleanly: %s", gotBodies[0])
	}
}

func TestChatGPTSoundMCPProxyRejectsDisallowedRequestsWithoutDispatch(t *testing.T) {
	var upstreamCalls atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	s := testService(t)
	testAccount(t, s, "chatgpt", up, false)
	token := configureChatGPTBackendRoutes(t, s, up.URL, []string{"POST /ps/mcp", "GET /ps/mcp", "POST /ps/mcp/sub"})

	cases := []struct {
		name        string
		method      string
		path        string
		contentType string
		encoding    string
		body        string
		wantStatus  int
	}{
		{"wrong method", http.MethodGet, "/chatgpt-backend/ps/mcp", "application/json", "", "", http.StatusForbidden},
		{"query param", http.MethodPost, "/chatgpt-backend/ps/mcp?route=1", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`, http.StatusForbidden},
		{"subpath", http.MethodPost, "/chatgpt-backend/ps/mcp/sub", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`, http.StatusForbidden},
		{"wrong content type", http.MethodPost, "/chatgpt-backend/ps/mcp", "text/plain", "", `{}`, http.StatusUnsupportedMediaType},
		{"compressed body", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "gzip", `{}`, http.StatusUnsupportedMediaType},
		{"batch array", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `[{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}]`, http.StatusBadRequest},
		{"tools/list method", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`, http.StatusForbidden},
		{"sound.extend_audio tool", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.extend_audio","arguments":{"caption":{"description":"hi"},"seconds":5}}}`, http.StatusForbidden},
		{"sound.list_generations tool", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.list_generations","arguments":{}}}`, http.StatusForbidden},
		{"arbitrary tool", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"gmail.search","arguments":{}}}`, http.StatusForbidden},
		{"top-level _meta", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","_meta":{"target":"x"},"params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`, http.StatusBadRequest},
		{"params _meta", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","_meta":{"x":1},"arguments":{"task_id":"ag_0123456789abcdef"}}}`, http.StatusBadRequest},
		{"arguments _meta", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"_meta":{"x":1},"caption":{"description":"hi"},"seconds":5}}}`, http.StatusBadRequest},
		{"source_state in generate_audio", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"caption":{"description":"hi"},"seconds":5,"source_state":{"file_id":"f1"}}}}`, http.StatusBadRequest},
		{"duplicate json keys", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","method":"tools/list","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`, http.StatusBadRequest},
		{"string seconds", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"caption":{"description":"hi"},"seconds":"5"}}}`, http.StatusBadRequest},
		{"non-tenths seconds", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"caption":{"description":"hi"},"seconds":1.25}}}`, http.StatusBadRequest},
		{"bad task_id", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"../secret"}}}`, http.StatusBadRequest},
		{"oversized body", http.MethodPost, "/chatgpt-backend/ps/mcp", "application/json", "", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.generate_audio","arguments":{"caption":{"description":"` + strings.Repeat("a", 300<<10) + `"},"seconds":5}}}`, http.StatusRequestEntityTooLarge},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
			req.Header.Set("Authorization", "Bearer "+token)
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			if tc.encoding != "" {
				req.Header.Set("Content-Encoding", tc.encoding)
			}
			rr := webtest.Serve(s.ServeHTTP, req)
			if rr.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body: %s)", rr.Code, tc.wantStatus, rr.Body.String())
			}
		})
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("disallowed requests reached upstream (%d calls)", upstreamCalls.Load())
	}
}

func TestChatGPTSoundBackendDefaults(t *testing.T) {
	s := testService(t)
	up := httptest.NewTLSServer(http.NotFoundHandler())
	defer up.Close()
	testAccount(t, s, "chatgpt", up, false)
	preset, ok := routePresetByID("chatgpt-backend")
	if !ok {
		t.Fatal("missing backend preset")
	}
	for _, tc := range []struct {
		name  string
		route Route
		want  bool
	}{
		{"new preset", preset.NewRoute("chatgpt", "chatgpt-backend", ""), true},
		{"existing preset", Route{Profile: "chatgpt-backend"}, true},
		{"restricted backend", Route{Profile: "chatgpt-backend", Allow: []string{"GET /wham/usage", "POST /transcribe"}}, false},
		{"unprofiled route", Route{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse(preset.Upstream)
			must.NoErr(t, err)
			tc.route.Account = "account"
			ar := activeRoute{Route: tc.route, target: target, origin: "https://chatgpt.com:443"}
			req := httptest.NewRequest(http.MethodPost, preset.Upstream+"/ps/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`))
			req.Header.Set("Content-Type", "application/json")
			status, msg, next := s.guardChatGPTSoundMCP(httptest.NewRecorder(), req, ar, "/ps/mcp", time.Now().Add(time.Minute))
			if (status == 0) != tc.want || tc.want && (next == nil || !chatGPTSoundRequestVerified(next)) {
				t.Fatalf("Sound guard status %d: %s", status, msg)
			}
			account := accountRecord{AccountInfo: AccountInfo{Kind: "chatgpt"}}
			if accountRequestAllowed(account, req, ar) != tc.want {
				t.Fatalf("expected transport allowed=%t", tc.want)
			}
		})
	}
}

func TestChatGPTSoundAccountPolicyAndOriginScope(t *testing.T) {
	account := accountRecord{AccountInfo: AccountInfo{Name: "account", Kind: "chatgpt"}}
	for _, tc := range []struct {
		name   string
		origin string
		base   string
		method string
		path   string
		allow  []string
		want   bool
	}{
		{"empty allow denies ps/mcp", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", nil, false},
		{"empty allow preserves wham/usage", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "GET", "/wham/usage", nil, true},
		{"empty allow preserves transcribe", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/transcribe", nil, true},
		{"wildcard allow denies ps/mcp", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", []string{"POST /*"}, false},
		{"ps wildcard allow denies ps/mcp", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", []string{"POST /ps/*"}, false},
		{"explicit POST /ps/mcp permits", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", []string{"GET /wham/usage", "POST /transcribe", "POST /ps/mcp"}, true},
		{"explicit exact POST =/ps/mcp permits", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", []string{"POST =/ps/mcp"}, true},
		{"route allowlist without ps/mcp denies", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp", []string{"GET /wham/usage"}, false},
		{"wrong origin api.openai.com", "https://api.openai.com:443", "https://api.openai.com/backend-api", "POST", "/ps/mcp", []string{"POST /ps/mcp"}, false},
		{"GET ps/mcp denied", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "GET", "/ps/mcp", []string{"GET /ps/mcp", "POST /ps/mcp"}, false},
		{"query string denied", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp?x=1", []string{"POST /ps/mcp"}, false},
		{"subpath denied", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/ps/mcp/extra", []string{"POST /ps/mcp"}, false},
		{"generic files endpoint denied", "https://chatgpt.com:443", "https://chatgpt.com/backend-api", "POST", "/files", []string{"POST /files"}, false},
		{"codex subpath ps/mcp denied", "https://chatgpt.com:443", "https://chatgpt.com/backend-api/codex", "POST", "/ps/mcp", []string{"POST /ps/mcp"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target, err := url.Parse(tc.base)
			must.NoErr(t, err)
			route := activeRoute{Route: Route{Allow: tc.allow}, target: target, origin: tc.origin}
			req := httptest.NewRequest(tc.method, tc.base+tc.path, nil)
			if got := accountRequestAllowed(account, req, route); got != tc.want {
				t.Fatalf("accountRequestAllowed = %t, want %t", got, tc.want)
			}
		})
	}

	if note := providerplan.Notes["chatgpt-backend"]; !strings.Contains(note, "POST /ps/mcp") {
		t.Fatalf("chatgpt-backend preset note should document POST /ps/mcp: %q", note)
	}
}

func TestChatGPTSoundMCPProxyCustomAllowRequiresExactRule(t *testing.T) {
	var upstreamPaths []string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamPaths = append(upstreamPaths, r.URL.Path)
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{}`)
	}))
	defer up.Close()

	s := testService(t)
	testAccount(t, s, "chatgpt", up, false)
	// Route with usage, transcribe, and a broad /ps/ prefix (not exact POST /ps/mcp):
	// usage/transcribe stay allowed, while /ps/mcp is denied without explicit opt-in.
	token := configureChatGPTBackendRoutes(t, s, up.URL, []string{"GET /wham/usage", "POST /transcribe", "POST /ps/"})

	mcpReq := httptest.NewRequest(http.MethodPost, "/chatgpt-backend/ps/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"sound.get_audio_result","arguments":{"task_id":"ag_0123456789abcdef"}}}`))
	mcpReq.Header.Set("Authorization", "Bearer "+token)
	mcpReq.Header.Set("Content-Type", "application/json")
	webtest.Status(t, webtest.Serve(s.ServeHTTP, mcpReq), http.StatusForbidden)

	usageReq := httptest.NewRequest(http.MethodGet, "/chatgpt-backend/wham/usage", nil)
	usageReq.Header.Set("Authorization", "Bearer "+token)
	webtest.Status(t, webtest.Serve(s.ServeHTTP, usageReq), http.StatusOK)

	if len(upstreamPaths) != 1 || upstreamPaths[0] != "/backend-api/wham/usage" {
		t.Fatalf("unexpected upstream paths: %v", upstreamPaths)
	}
}

func TestAccountTransportFailsClosedWithoutSoundVerificationContext(t *testing.T) {
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("unverified Sound MCP request reached upstream")
	}))
	defer up.Close()
	s := testService(t)
	testAccount(t, s, "chatgpt", up, false)
	target, _ := url.Parse(up.URL + "/backend-api")
	origin, _ := Origin(up.URL)
	tr := &accountTransport{
		service: s,
		base:    s.transport,
		route:   activeRoute{Route: Route{Account: "account", Allow: []string{"POST /ps/mcp"}}, target: target, origin: origin},
	}
	req := httptest.NewRequest(http.MethodPost, up.URL+"/backend-api/ps/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if _, err := tr.RoundTrip(req); err == nil {
		t.Fatal("expected unverified Sound MCP transport request to fail closed")
	}
}
