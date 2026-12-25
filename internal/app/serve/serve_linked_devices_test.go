package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestPeerBootstrapAndHealthExposeScopedReadOnlyIdentity(t *testing.T) {
	server := newTestServeServer()
	defer server.sessionMgr.Close()
	server.cfg.ui = true
	server.cfg.basePath = "/chat"
	server.cfg.requireAuth = true
	server.cfg.token = "owner-token"
	server.cfg.agentName = "agent"
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	request = linkeddevices.WithDevicePrincipal(request, linkeddevices.DevicePrincipal{DeviceID: "device", Scope: linkeddevices.ScopeWebV1})
	for _, path := range []string{"/", "/index.html", "/session-1"} {
		peerRequest := request.Clone(request.Context())
		peerRequest.URL.Path = path
		// Exercise both explicit index and SPA fallback through the shared shell handler.
		recorder := webtest.Serve(server.handleUI, peerRequest)
		body := recorder.Body.String()
		if recorder.Code != http.StatusOK || !strings.Contains(body, `TERM_LLM_AUTH_MODE="linked-devices"`) || !strings.Contains(body, `TERM_LLM_LINKED_DEVICES_SCOPE="web-v1"`) {
			t.Fatalf("%s: peer bootstrap marker missing: %d %s", path, recorder.Code, body)
		}
	}
	owner := webtest.Serve(server.handleUI, httptest.NewRequest(http.MethodGet, "/", nil))
	ownerBody := owner.Body.String()
	if strings.Contains(ownerBody, `TERM_LLM_LINKED_DEVICES_SCOPE`) {
		t.Fatal("cached owner shell inherited peer bootstrap marker")
	}
	recorder := webtest.Serve(server.handleHealth, request)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"agent":"agent"`) {
		t.Fatalf("peer health = %d %s", recorder.Code, recorder.Body.String())
	}
}

func TestPasskeyHealthIdentityRejectsBearerButTrustsLinkedDevice(t *testing.T) {
	server := newTestServeServer()
	defer server.sessionMgr.Close()
	server.cfg.requireAuth = true
	server.cfg.token = "legacy-owner-token"
	server.cfg.agentName = "agent"
	server.browserAuth = browserauth.NewWebHandler(newTestPasskeyHub(t, "/chat").passkey)

	bearer := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	bearer.Header.Set("Authorization", "Bearer legacy-owner-token")
	recorder := webtest.Serve(server.handleHealth, bearer)
	if strings.Contains(recorder.Body.String(), `"agent"`) {
		t.Fatalf("passkey-mode bearer exposed identity: %s", recorder.Body.String())
	}

	device := linkeddevices.WithDevicePrincipal(bearer, linkeddevices.DevicePrincipal{DeviceID: "device", Scope: linkeddevices.ScopeWebV1})
	recorder = webtest.Serve(server.handleHealth, device)
	if !strings.Contains(recorder.Body.String(), `"agent":"agent"`) {
		t.Fatalf("linked-device health omitted identity in passkey mode: %s", recorder.Body.String())
	}
}

func TestPeerCapabilitiesAdvertiseDeviceToolsButNotOwnerControls(t *testing.T) {
	server := newTestServeServer()
	defer server.sessionMgr.Close()
	server.cfg.ui = true
	server.startupDir = t.TempDir() // non-Git host
	request := httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil)
	request = linkeddevices.WithDevicePrincipal(request, linkeddevices.DevicePrincipal{DeviceID: "device", Scope: linkeddevices.ScopeWebV1})
	recorder := webtest.Serve(server.handleCapabilities, request)
	webtest.Status(t, recorder, http.StatusOK)
	var payload map[string]any
	must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	linked := payload["linked_devices"].(map[string]any)
	if linked["active"] != true || linked["scope"] != linkeddevices.ScopeWebV1 || linked["owner_controls"] != false ||
		linked["uploads"] != true || linked["mcp"] != true || linked["goals"] != true ||
		linked["voice"] != false || linked["push_notifications"] != false || linked["device_tools"] != true {
		t.Fatalf("linked-device capabilities = %#v", linked)
	}
	attachments := payload["attachments"].(map[string]any)
	if attachments["upload_refs"].(map[string]any)["version"] != float64(1) || attachments["max_bytes"].(float64) <= 32<<10 {
		t.Errorf("paired composer lost host attachment policy: %#v", attachments)
	}
	for _, feature := range []string{"projects", "worktrees", "shell", "live"} {
		value, _ := payload[feature].(map[string]any)
		if value["enabled"] != false {
			t.Errorf("%s capability = %#v, want disabled", feature, value)
		}
	}
}

func TestServeAuthAdmitsOnlyVerifiedMobilePrincipal(t *testing.T) {
	server := &serveServer{cfg: serveServerConfig{requireAuth: true, token: "owner-token"}}
	handler := server.auth(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })

	ordinary := httptest.NewRequest(http.MethodGet, "/v1/sessions", nil)
	recorder := webtest.Serve(handler, ordinary)
	webtest.Status(t, recorder, http.StatusUnauthorized, "ordinary unauthenticated request")

	device := linkeddevices.WithDevicePrincipal(ordinary, linkeddevices.DevicePrincipal{DeviceID: "device", Scope: linkeddevices.ScopeWebV1})
	recorder = webtest.Serve(handler, device)
	webtest.Status(t, recorder, http.StatusNoContent, "verified mobile principal")

	wrongScope := linkeddevices.WithDevicePrincipal(ordinary, linkeddevices.DevicePrincipal{DeviceID: "device", Scope: "owner"})
	recorder = webtest.Serve(handler, wrongScope)
	webtest.Status(t, recorder, http.StatusUnauthorized, "wrong-scope principal")
}
