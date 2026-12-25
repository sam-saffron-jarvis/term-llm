package hubhost

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	apphub "github.com/term-llm/term-llm/internal/app/serve/hub"
	"github.com/term-llm/term-llm/internal/app/serve/hubnode"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"

	"github.com/term-llm/term-llm/internal/app/serve/csp"
	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/widgets"
)

func resetHubRegistrationForTest() func() {
	hubRegistrationCfg.Lock()
	prevToken, prevFromEnv := hubRegistrationCfg.token, hubRegistrationCfg.tokenFromEnv
	hubRegistrationCfg.token, hubRegistrationCfg.tokenFromEnv = "", false
	hubRegistrationCfg.Unlock()
	return func() {
		hubRegistrationCfg.Lock()
		hubRegistrationCfg.token, hubRegistrationCfg.tokenFromEnv = prevToken, prevFromEnv
		hubRegistrationCfg.Unlock()
	}
}

// hubWithBackend spins up a fake node serve and returns a hub fronting it as
// node "alpha" with the given base path and a fixed token.
func hubWithBackend(t *testing.T, basePath string, h http.HandlerFunc) *hubServer {
	t.Helper()
	backend := httptest.NewServer(h)
	t.Cleanup(backend.Close)
	return newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{{
		ID:       "alpha",
		Name:     "Alpha",
		Source:   hub.SourceConfig,
		URL:      backend.URL,
		BasePath: basePath,
		Token:    "tkn-123",
	}}}), nil)
}

type fakeHubResolver struct{ nodes []hub.Node }

func (f fakeHubResolver) Source() string             { return hub.SourceConfig }
func (f fakeHubResolver) Nodes() ([]hub.Node, error) { return f.nodes, nil }

func TestHubAuthProtectsDashboardAPIAndProxy(t *testing.T) {
	var gotAuth, gotSessionID string
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotSessionID = r.Header.Get(requestSessionIDHeader)
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	webtest.Status(t, rec, http.StatusOK, "/healthz without auth")

	for _, path := range []string{"/", "/api/nodes", "/node/alpha/"} {
		rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without auth status = %d, want 401", path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/node/alpha/v1/models", nil)
	req.Header.Set("Authorization", "bearer hub-secret")
	req.Header.Set(requestSessionIDHeader, "sess-safe")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "authorized proxy")
	if gotAuth != "Bearer tkn-123" {
		t.Fatalf("backend Authorization = %q, want node token injection", gotAuth)
	}
	if gotSessionID != "sess-safe" {
		t.Fatalf("backend %s = %q, want sess-safe", requestSessionIDHeader, gotSessionID)
	}
}

func TestHubProxiesProjectWorktreeRoutes(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotQuery, gotAuth = r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")
		io.WriteString(w, `{"ok":true}`)
	})
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha/v1/projects/prj_one/worktrees/diff?dir=%2Fmanaged%2Fone", nil))
	if rec.Code != http.StatusOK || gotPath != "/chat/v1/projects/prj_one/worktrees/diff" || gotQuery != "dir=%2Fmanaged%2Fone" || gotAuth != "Bearer tkn-123" {
		t.Fatalf("project proxy status=%d path=%q query=%q auth=%q body=%s", rec.Code, gotPath, gotQuery, gotAuth, rec.Body.String())
	}
}

func TestHubAuthQueryTokenSetsCookie(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/?token=hub-secret", nil))
	webtest.Status(t, rec, http.StatusFound, "query token")
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("redirect location = %q, want /", loc)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Name != apphub.AuthCookieName || cookies[0].Value != "hub-secret" || !cookies[0].HttpOnly {
		t.Fatalf("auth cookie = %#v", cookies)
	}

	req := httptest.NewRequest(http.MethodGet, "/node/alpha/v1/models", nil)
	req.AddCookie(cookies[0])
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "cookie-auth proxy")
}

func TestHubBasePathRebasesProxyDashboardLinksAndRedirects(t *testing.T) {
	const body = `<html><head><base href="/chat/"><script>window.TERM_LLM_UI_PREFIX="/chat";</script></head><body></body></html>`
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat/healthz" {
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"status":"ok","agent":"alpha-agent"}`)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, body)
	})
	s.basePath = "/hub"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/node/alpha/", nil))
	webtest.Status(t, rec, http.StatusOK, "proxy")
	got := rec.Body.String()
	for _, want := range []string{
		`<base href="/hub/node/alpha/">`,
		`window.TERM_LLM_UI_PREFIX="/hub/node/alpha"`,
		`window.TERM_LLM_HUB={"nodeBasePath":"/chat","nodeId":"alpha","nodeName":"Alpha","url":"/hub/"}`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("proxied HTML missing %q: %s", want, got)
		}
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/node/alpha?x=1", nil))
	webtest.Status(t, rec, http.StatusTemporaryRedirect, "bare node")
	if loc := rec.Header().Get("Location"); loc != "/hub/node/alpha/?x=1" {
		t.Fatalf("bare node redirect = %q, want /hub/node/alpha/?x=1", loc)
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/api/nodes", nil))
	webtest.Status(t, rec, http.StatusOK, "nodes")
	var resp struct {
		Nodes []hubNodeView `json:"nodes"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &resp), "decode nodes")
	if len(resp.Nodes) != 1 || resp.Nodes[0].ProxyPath != "/hub/node/alpha/" {
		t.Fatalf("nodes response = %+v", resp.Nodes)
	}
}

func TestHubBasePathAuthRedirectsAndLoginAction(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"
	s.basePath = "/hub"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub?token=hub-secret", nil))
	webtest.Status(t, rec, http.StatusTemporaryRedirect, "base path slash")
	if loc := rec.Header().Get("Location"); loc != "/hub/?token=hub-secret" {
		t.Fatalf("base path slash redirect = %q, want query preserved", loc)
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/?token=hub-secret&next=1", nil))
	webtest.Status(t, rec, http.StatusFound, "query token")
	if loc := rec.Header().Get("Location"); loc != "/hub/?next=1" {
		t.Fatalf("query token redirect = %q, want /hub/?next=1", loc)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) != 1 || cookies[0].Path != "/hub/" {
		t.Fatalf("auth cookie = %#v, want path /hub/", cookies)
	}

	req := httptest.NewRequest(http.MethodGet, "/hub/node/alpha/", nil)
	req.Header.Set("Accept", "text/html")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "login")
	if body := rec.Body.String(); !strings.Contains(body, `action="/hub/node/alpha/"`) {
		t.Fatalf("login action not under base path: %s", body)
	}
}

func TestHubAuthBrowserNavigationShowsLoginPage(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"
	h := s.handler()

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Accept", "text/html")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "browser login")
	body := rec.Body.String()
	for _, want := range []string{
		"Hub - term-llm",
		`href="/dist/hub.css?v=`,
		`type="module" src="/dist/hub.js?v=`,
		`data-hub-config=`,
		`&#34;page&#34;:&#34;bearer-login&#34;`,
		"term-llm Hub",
		"Hub token",
		`name="token"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("login page missing %q: %s", want, body)
		}
	}
	if strings.Contains(body, "invalid hub authentication credentials") || strings.Contains(body, "invalid_api_key") {
		t.Fatalf("login page should not show API JSON error: %s", body)
	}
}

func TestHubAuthInvalidBrowserTokenShowsLoginError(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"

	req := httptest.NewRequest(http.MethodGet, "/?token=wrong", nil)
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	rec := webtest.Serve(s.handler().ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "invalid browser token")
	if body := rec.Body.String(); !strings.Contains(body, "not accepted") || !strings.Contains(body, "Hub token") {
		t.Fatalf("invalid token login body = %q", body)
	}
}

func TestHubAuthAPIStillReturnsJSONError(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"

	req := httptest.NewRequest(http.MethodGet, "/api/nodes", nil)
	req.Header.Set("Accept", "text/html")
	rec := webtest.Serve(s.handler().ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "API")
	ct := rec.Header().Get("Content-Type")
	if !strings.Contains(ct, "application/json") {
		t.Fatalf("API content-type = %q, want JSON", ct)
	}
	if body := rec.Body.String(); !strings.Contains(body, "invalid_api_key") || strings.Contains(body, "Hub token") {
		t.Fatalf("API body = %q", body)
	}
}

func TestHubRegistrationInfoRequiresHubAuthAndNoStores(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	s.requireAuth = true
	s.token = "hub-secret"
	s.registrationToken = "reg-secret"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/registration-info", nil))
	webtest.Status(t, rec, http.StatusUnauthorized, "unauthenticated")
	if strings.Contains(rec.Body.String(), "reg-secret") {
		t.Fatalf("unauthenticated response leaked registration token: %s", rec.Body.String())
	}

	req := httptest.NewRequest(http.MethodGet, "/api/registration-info", nil)
	req.Header.Set("Authorization", "Bearer hub-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "authenticated")
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var info hubRegistrationInfo
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &info), "decode registration info")
	if !info.Enabled || !info.TokenConfigured || !info.CanPersistNodes || info.RegistrationToken != "reg-secret" {
		t.Fatalf("registration info = %+v", info)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/registration-info", nil)
	req.Header.Set("Authorization", "Bearer hub-secret")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusForbidden, "cross-site")

	req = httptest.NewRequest(http.MethodPost, "/api/registration-info", nil)
	req.Header.Set("Authorization", "Bearer hub-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "GET" {
		t.Fatalf("method status=%d allow=%q, want 405 Allow: GET", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestHubIndexBootstrapDoesNotEmbedRegistrationToken(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	s.registrationToken = "reg-secret"

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/", nil))
	webtest.Status(t, rec, http.StatusOK, "index")
	body := rec.Body.String()
	for _, want := range []string{
		`id="root"`,
		`data-hub-config=`,
		`&#34;page&#34;:&#34;dashboard&#34;`,
		`&#34;canAddNodes&#34;:true`,
		`src="/dist/hub.js?v=`,
		`href="/dist/hub.css?v=`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("index missing %q: %s", want, body)
		}
	}
	for _, forbidden := range []string{"reg-secret", "api/registration-info", "copyButtonFeedback", "<script>"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("index contains forbidden value %q: %s", forbidden, body)
		}
	}
}

func TestHubBasePathMountsDashboardAPIAndProxy(t *testing.T) {
	const body = `<html><head><base href="/chat/"><script>window.TERM_LLM_UI_PREFIX="/chat";</script></head><body></body></html>`
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, body)
	})
	s.basePath = "/hub"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	webtest.Status(t, rec, http.StatusOK, "root healthz")

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/nodes", nil))
	webtest.Status(t, rec, http.StatusNotFound, "unmounted API")

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub", nil))
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/hub/" {
		t.Fatalf("mount redirect status=%d location=%q, want 307 /hub/", rec.Code, rec.Header().Get("Location"))
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/", nil))
	webtest.Status(t, rec, http.StatusOK, "index")
	for _, want := range []string{
		`&#34;basePath&#34;:&#34;/hub&#34;`,
		`href="/hub/dist/hub.css?v=`,
		`src="/hub/dist/hub.js?v=`,
	} {
		if !strings.Contains(rec.Body.String(), want) {
			t.Fatalf("index missing mounted bootstrap value %q: %s", want, rec.Body.String())
		}
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/api/nodes", nil))
	webtest.Status(t, rec, http.StatusOK, "nodes")
	var nodesResp struct {
		Nodes []hubNodeView `json:"nodes"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &nodesResp), "decode nodes response")
	if len(nodesResp.Nodes) != 1 || nodesResp.Nodes[0].ProxyPath != "/hub/node/alpha/" {
		t.Fatalf("nodes response = %+v, want prefixed proxy path", nodesResp.Nodes)
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/node/alpha", nil))
	if rec.Code != http.StatusTemporaryRedirect || rec.Header().Get("Location") != "/hub/node/alpha/" {
		t.Fatalf("node redirect status=%d location=%q, want 307 /hub/node/alpha/", rec.Code, rec.Header().Get("Location"))
	}

	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/node/alpha/", nil))
	webtest.Status(t, rec, http.StatusOK, "node proxy")
	got := rec.Body.String()
	for _, want := range []string{`<base href="/hub/node/alpha/">`, `window.TERM_LLM_UI_PREFIX="/hub/node/alpha"`, `"nodeBasePath":"/chat"`, `"url":"/hub/"`} {
		if !strings.Contains(got, want) {
			t.Fatalf("proxied node body missing %q: %s", want, got)
		}
	}
}

func TestHubAuthQueryTokenRedirectsInsideBasePath(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "ok")
	})
	s.requireAuth = true
	s.token = "hub-secret"
	s.basePath = "/hub"
	h := s.handler()

	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/?token=hub-secret", nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/hub/" {
		t.Fatalf("query token redirect status=%d location=%q, want 302 /hub/", rec.Code, rec.Header().Get("Location"))
	}

	req := httptest.NewRequest(http.MethodGet, "/hub/", nil)
	req.Header.Set("Accept", "text/html")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "login")
	if !strings.Contains(rec.Body.String(), `action="/hub/"`) {
		t.Fatalf("login form action not mounted: %s", rec.Body.String())
	}
}

func TestHubBasePathRejectsEncodedSeparators(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), nil)
	s.basePath = "/hub"
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/node/a%2fb/", nil))
	webtest.Status(t, rec, http.StatusBadRequest)
}

func TestNormalizeHubBasePath(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{in: "", want: ""},
		{in: "/", want: ""},
		{in: "hub", want: "/hub"},
		{in: "/hub/", want: "/hub"},
		{in: "/hub//private", want: "/hub/private"},
		{in: "https://wasnotwas.com/hub", wantErr: true},
		{in: "/hub?x=1", wantErr: true},
		{in: "/hub/../admin", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, err := normalizeHubBasePath(tc.in)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("normalizeHubBasePath(%q) = %q, want error", tc.in, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("normalizeHubBasePath(%q): %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("normalizeHubBasePath(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestHubRegistrationInfoDisabledOmitsToken(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/registration-info", nil))
	webtest.Status(t, rec, http.StatusOK)
	var info hubRegistrationInfo
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &info), "decode registration info")
	if info.Enabled || info.TokenConfigured || !info.CanPersistNodes || info.RegistrationToken != "" {
		t.Fatalf("disabled registration info = %+v", info)
	}
	if strings.Contains(rec.Body.String(), "registration_token") {
		t.Fatalf("disabled response should omit registration_token: %s", rec.Body.String())
	}
}

func TestHubRegistrationInfoWithTokenButNoStoreOmitsToken(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), nil)
	s.registrationToken = "reg-secret"

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/registration-info", nil))
	webtest.Status(t, rec, http.StatusOK)
	var info hubRegistrationInfo
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &info), "decode registration info")
	if info.Enabled || !info.TokenConfigured || info.CanPersistNodes || info.RegistrationToken != "" {
		t.Fatalf("persistence-disabled registration info = %+v", info)
	}
	if strings.Contains(rec.Body.String(), "reg-secret") || strings.Contains(rec.Body.String(), "registration_token") {
		t.Fatalf("persistence-disabled response leaked token: %s", rec.Body.String())
	}
}

func TestHubRegisterNodeCreatesUpdatesAndAuthenticatesReverseNode(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	s.registrationToken = "reg-secret"
	h := s.handler()

	payload := `{"id":"docker-a","name":"Docker A","connection":"reverse","base_path":"/chat","token":"node-token-1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer reg-secret")
	req.Header.Set("Content-Type", "application/json")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusCreated, "register")
	body := rec.Body.String()
	if strings.Contains(body, "node-token-1") || !strings.Contains(body, `"created":true`) || !strings.Contains(body, `"has_token":true`) {
		t.Fatalf("register response leaked/missed fields: %s", body)
	}

	authReq := httptest.NewRequest(http.MethodGet, "/api/connect?node_id=docker-a", nil)
	authReq.Header.Set(hubNodeIDHeader, "docker-a")
	authReq.Header.Set("Authorization", "Bearer node-token-1")
	if node, err := s.authenticateNode(authReq); err != nil || node.ID != "docker-a" {
		t.Fatalf("registered node did not authenticate: node=%+v err=%v", node, err)
	}

	payload = `{"id":"docker-a","name":"Docker A2","connection":"reverse","base_path":"/chat","token":"node-token-2"}`
	req = httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer reg-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "update")
	if strings.Contains(rec.Body.String(), "node-token-2") || !strings.Contains(rec.Body.String(), `"created":false`) {
		t.Fatalf("update response = %s", rec.Body.String())
	}

	authReq = httptest.NewRequest(http.MethodGet, "/api/connect?node_id=docker-a", nil)
	authReq.Header.Set(hubNodeIDHeader, "docker-a")
	authReq.Header.Set("Authorization", "Bearer node-token-2")
	if node, err := s.authenticateNode(authReq); err != nil || node.Name != "Docker A2" {
		t.Fatalf("updated node did not authenticate: node=%+v err=%v", node, err)
	}
}

func TestHubRegisterNodeAuthDisabledAndConflict(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{{
		ID:         "static-a",
		Name:       "Static A",
		Connection: "reverse",
		BasePath:   "/chat",
		Token:      "static-token",
		Source:     hub.SourceConfig,
	}}}, store), store)
	h := s.handler()

	req := httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(`{"id":"docker-a","base_path":"/chat","token":"node-token"}`))
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusNotFound, "disabled registration")

	s.registrationToken = "reg-secret"
	req = httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(`{"id":"docker-a","base_path":"/chat","token":"node-token"}`))
	req.Header.Set("Authorization", "Bearer wrong")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "wrong token")

	req = httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(`{"id":"static-a","base_path":"/chat","token":"node-token"}`))
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusConflict, "static conflict")
}

func TestHubUnregisterNodeRemovesRegisteredNodeIdempotently(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	s.registrationToken = "reg-secret"
	h := s.handler()

	payload := `{"id":"docker-a","name":"Docker A","connection":"reverse","base_path":"/chat","token":"node-token-1"}`
	req := httptest.NewRequest(http.MethodPost, "/api/register-node", strings.NewReader(payload))
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusCreated, "register")

	req = httptest.NewRequest(http.MethodDelete, "/api/register-node/docker-a", nil)
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "unregister")
	if body := rec.Body.String(); !strings.Contains(body, `"id":"docker-a"`) || !strings.Contains(body, `"removed":true`) {
		t.Fatalf("unregister response = %s", body)
	}

	authReq := httptest.NewRequest(http.MethodGet, "/api/connect?node_id=docker-a", nil)
	authReq.Header.Set(hubNodeIDHeader, "docker-a")
	authReq.Header.Set("Authorization", "Bearer node-token-1")
	if node, err := s.authenticateNode(authReq); err == nil || node.ID == "docker-a" {
		t.Fatalf("unregistered node authenticated: node=%+v err=%v", node, err)
	}

	req = httptest.NewRequest(http.MethodDelete, "/api/register-node/docker-a", nil)
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusOK, "idempotent unregister")
	if !strings.Contains(rec.Body.String(), `"removed":false`) {
		t.Fatalf("idempotent unregister response = %s", rec.Body.String())
	}
}

func TestHubUnregisterNodeAuthDisabledAndMethod(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	h := s.handler()

	req := httptest.NewRequest(http.MethodDelete, "/api/register-node/docker-a", nil)
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusNotFound, "disabled unregister")

	s.registrationToken = "reg-secret"
	req = httptest.NewRequest(http.MethodDelete, "/api/register-node/docker-a", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusUnauthorized, "wrong token unregister")

	req = httptest.NewRequest(http.MethodPost, "/api/register-node/docker-a", nil)
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec = webtest.Serve(h.ServeHTTP, req)
	if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "DELETE" {
		t.Fatalf("method status=%d allow=%q, want 405 Allow: DELETE", rec.Code, rec.Header().Get("Allow"))
	}
}

func TestHubUnregisterNodeRejectsDirectLocalNode(t *testing.T) {
	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	must.NoErr(t, must.ErrOf(store.Add(hub.Node{ID: "direct-a", Name: "Direct A", URL: "http://127.0.0.1:1", BasePath: "/chat", Token: "direct-token"})), "add direct node")
	s := newHubServer(hub.NewRegistry(store), store)
	s.registrationToken = "reg-secret"
	h := s.handler()

	req := httptest.NewRequest(http.MethodDelete, "/api/register-node/direct-a", nil)
	req.Header.Set("Authorization", "Bearer reg-secret")
	rec := webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusForbidden, "unregister direct")
	if _, ok := s.registry.Lookup("direct-a"); !ok {
		t.Fatal("direct local node was removed by registration token")
	}
}

func TestUnregisterServeHubNodeClient(t *testing.T) {
	var gotAuth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/register-node/docker-a" || r.Method != http.MethodDelete {
			t.Fatalf("unexpected deregistration request %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		wire.WriteJSON(w, http.StatusOK, map[string]any{"id": "docker-a", "removed": true})
	}))
	defer ts.Close()

	must.NoErr(t, hubnode.Unregister(t.Context(), ts.Client(), ts.URL, "reg-secret", "docker-a"), "unregisterServeHubNode")
	if gotAuth != "Bearer reg-secret" {
		t.Fatalf("request auth=%q", gotAuth)
	}
}

func TestHubRegisterServeNodeClient(t *testing.T) {
	var gotAuth string
	var got hubRegisterNodeRequest
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/register-node" || r.Method != http.MethodPost {
			t.Fatalf("unexpected registration request %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		must.NoErr(t, json.NewDecoder(r.Body).Decode(&got), "decode request")
		wire.WriteJSON(w, http.StatusCreated, map[string]any{"node": map[string]any{"id": got.ID, "has_token": true}, "created": true})
	}))
	defer ts.Close()

	must.NoErr(t, hubnode.Register(t.Context(), ts.Client(), ts.URL, "reg-secret", hubRegisterNodeRequest{
		ID:         "docker-a",
		Name:       "Docker A",
		Connection: "reverse",
		BasePath:   "/chat",
		Token:      "node-token",
	}), "registerServeHubNode")
	if gotAuth != "Bearer reg-secret" || got.ID != "docker-a" || got.Token != "node-token" || got.Connection != "reverse" {
		t.Fatalf("request auth=%q body=%+v", gotAuth, got)
	}
}

func TestResolveServeHubRegistrationTokenScrubsEnv(t *testing.T) {
	defer resetHubRegistrationForTest()()
	captureHubRegistrationEnv()

	t.Setenv(hubRegistrationTokenEnv, "env-reg")
	if got := ResolveRegistrationToken(""); got != "env-reg" {
		t.Fatalf("env token = %q, want env-reg", got)
	}
	if got := os.Getenv(hubRegistrationTokenEnv); got != "" {
		t.Fatalf("registration token env leaked: %q", got)
	}
	if env := RegistrationEnviron(); len(env) != 1 || env[0] != hubRegistrationTokenEnv+"=env-reg" {
		t.Fatalf("reload env = %#v, want captured registration token", env)
	}

	t.Setenv(hubRegistrationTokenEnv, "env-reg")
	if got := ResolveRegistrationToken("flag-reg"); got != "flag-reg" {
		t.Fatalf("flag token = %q, want flag-reg", got)
	}
	if got := os.Getenv(hubRegistrationTokenEnv); got != "" {
		t.Fatalf("registration token env leaked after flag override: %q", got)
	}
}

func TestHubAuthSkipsReverseConnectNodeAuth(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {})
	s.requireAuth = true
	s.token = "hub-secret"

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/connect", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want node-auth 401", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "hub authentication") {
		t.Fatalf("/api/connect should be gated by node auth, got body %q", rec.Body.String())
	}
}

func TestValidateHubBindAllowsPublicOnlyWithAuth(t *testing.T) {
	must.NoErr(t, validateHubBind("0.0.0.0", 8090, true), "public bind with auth")
	if err := validateHubBind("0.0.0.0", 8090, false); err == nil {
		t.Fatal("expected public bind without auth to fail")
	}
	must.NoErr(t, validateHubBind("127.0.0.1", 8090, false), "loopback bind without auth")
}

func TestHubProxyInjectsTokenAndStripsCredentials(t *testing.T) {
	var gotAuth, gotCookie, gotAPIKey, gotPath, gotQuery, gotFwdHost, gotFwdProto, gotFwdPrefix, gotPublicPrefix string
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		gotAPIKey = r.Header.Get("X-Api-Key")
		gotFwdHost = r.Header.Get("X-Forwarded-Host")
		gotFwdProto = r.Header.Get("X-Forwarded-Proto")
		gotFwdPrefix = r.Header.Get("X-Forwarded-Prefix")
		gotPublicPrefix = r.Header.Get(widgets.PublicPrefixHeader)
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		io.WriteString(w, "hello from node")
	})

	req := httptest.NewRequest(http.MethodGet, "/node/alpha/v1/models?limit=5", nil)
	// Client-supplied credentials must never reach the node; the hub injects
	// the real per-node token server-side.
	req.Header.Set("Authorization", "Bearer client-supplied")
	req.Header.Set("Cookie", "term_llm_token=client-cookie")
	req.Header.Set("X-Api-Key", "client-key")
	req.Header.Set("X-Forwarded-Host", "evil.example.com")
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Prefix", "/spoofed")
	req.Host = "hub.example.com"
	rec := webtest.Serve(s.handler().ServeHTTP, req)

	webtest.Status(t, rec, http.StatusOK)
	if gotAuth != "Bearer tkn-123" {
		t.Errorf("backend Authorization = %q, want injected token", gotAuth)
	}
	if gotCookie != "" || gotAPIKey != "" {
		t.Errorf("credentials leaked: cookie=%q apikey=%q", gotCookie, gotAPIKey)
	}
	if gotFwdHost != "hub.example.com" || gotFwdProto != "https" {
		t.Errorf("backend forwarded origin = %q %q, want hub.example.com https", gotFwdHost, gotFwdProto)
	}
	if gotFwdPrefix != "" {
		t.Errorf("backend client X-Forwarded-Prefix survived: %q", gotFwdPrefix)
	}
	if gotPublicPrefix != "/node/alpha" {
		t.Errorf("backend %s = %q, want trusted Hub mount /node/alpha", widgets.PublicPrefixHeader, gotPublicPrefix)
	}
	if gotPath != "/chat/v1/models" || gotQuery != "limit=5" {
		t.Errorf("backend path = %q query = %q", gotPath, gotQuery)
	}
}

func TestHubProxyRebasesAndInjectsHubContext(t *testing.T) {
	const body = `<html><head><base href="/chat/"><script>window.TERM_LLM_UI_PREFIX="/chat";</script></head><body></body></html>`
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		io.WriteString(w, body)
	})

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha/", nil))

	webtest.Status(t, rec, http.StatusOK)
	got := rec.Body.String()
	if !strings.Contains(got, `<base href="/node/alpha/">`) {
		t.Errorf("base tag not rebased: %s", got)
	}
	if !strings.Contains(got, `window.TERM_LLM_UI_PREFIX="/node/alpha"`) {
		t.Errorf("UI prefix not rebased: %s", got)
	}
	if !strings.Contains(got, `window.TERM_LLM_HUB={"nodeBasePath":"/chat","nodeId":"alpha","nodeName":"Alpha","url":"/"}`) {
		t.Errorf("hub context not injected: %s", got)
	}
	if cl := rec.Header().Get("Content-Length"); cl != fmt.Sprintf("%d", len(got)) {
		t.Errorf("Content-Length = %q, want %d", cl, len(got))
	}
}

func TestHubProxyAdaptsNodeCSP(t *testing.T) {
	// Length-changing case folds and invalid UTF-8 before and inside scripts
	// must not shift offsets or produce hashes of raw bytes.
	const prefixScript, ownScript = `window.TERM_LLM_UI_PREFIX="/chat";`, "window.TERM_LLM_UI_TITLE=\"İK\xffΩ\";"
	const body = "<html><head><title>İstanbul Kelvin Ωhm \xff</title><base href=\"/chat/\"><script>" + prefixScript + "</script><script>" + ownScript + "</script></head><body></body></html>"
	nodePolicy := csp.Policy{ScriptHashes: csp.InlineScriptHashes([]byte(body)), ReportURI: "/chat" + csp.ReportPath}
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		csp.Apply(w.Header(), csp.ModeReportOnly, nodePolicy)
		io.WriteString(w, body)
	})

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha/", nil))
	webtest.Status(t, rec, http.StatusOK)
	if got := rec.Header().Get(csp.HeaderEnforce); got != csp.Baseline {
		t.Fatalf("enforced baseline = %q", got)
	}
	policy := rec.Header().Get(csp.HeaderReportOnly)
	if !strings.Contains(policy, "report-uri /node/alpha"+csp.ReportPath) {
		t.Errorf("report-uri not rebased onto the node mount: %s", policy)
	}
	// Every inline script in the final document, including the rebased prefix
	// and the injected Hub context, must be allowed; nothing else is added.
	final := csp.InlineScriptHashes(rec.Body.Bytes())
	if len(final) != 3 {
		t.Fatalf("final document scripts = %d: %s", len(final), rec.Body.String())
	}
	for _, hash := range final {
		if !strings.Contains(policy, hash) {
			t.Errorf("policy lacks %s for the proxied document: %s", hash, policy)
		}
	}
	if strings.Count(policy, "'sha256-") != 4 { // node's two plus the rebased prefix and Hub context
		t.Errorf("unexpected hash set: %s", policy)
	}
	// Independently: sha256 of each script body as the browser decodes it.
	for _, visible := range []string{
		`window.TERM_LLM_UI_PREFIX="/node/alpha";`,
		"window.TERM_LLM_UI_TITLE=\"İK\uFFFDΩ\";",
		`window.TERM_LLM_HUB={"nodeBasePath":"/chat","nodeId":"alpha","nodeName":"Alpha","url":"/"};`,
	} {
		sum := sha256.Sum256([]byte(visible))
		if hash := "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"; !strings.Contains(policy, hash) {
			t.Errorf("policy lacks browser-visible hash for %q: %s", visible, policy)
		}
	}
}

func TestHubProxySkipsRebaseForOversizedHTML(t *testing.T) {
	body := `<html><head></head><body>` + strings.Repeat("x", hubHTMLRebaseMaxBytes) + `</body></html>`
	for _, encoded := range []bool{false, true} {
		t.Run(fmt.Sprintf("gzip=%v", encoded), func(t *testing.T) {
			target := &hubProxyTarget{nodeID: "alpha", nodeName: "Alpha", basePath: "/chat", mount: "/node/alpha"}
			req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(withHubProxyTarget(context.Background(), target))
			req.Header.Set("Accept-Encoding", "gzip")
			data := []byte(body)
			header := http.Header{"Content-Type": []string{"text/html; charset=utf-8"}}
			if encoded {
				var compressed bytes.Buffer
				writer := gzip.NewWriter(&compressed)
				_, _ = writer.Write(data)
				_ = writer.Close()
				data = compressed.Bytes()
				header.Set("Content-Encoding", "gzip")
			}
			header.Set("Content-Length", fmt.Sprint(len(data)))
			resp := &http.Response{
				StatusCode: http.StatusOK, Header: header,
				Body: io.NopCloser(bytes.NewReader(data)), Request: req,
				ContentLength: int64(len(data)),
			}
			must.NoErr(t, hubRebaseProxyResponse(resp), "hubRebaseProxyResponse")
			defer resp.Body.Close()
			got, err := io.ReadAll(resp.Body)
			must.NoErr(t, err, "read body")
			if string(got) != body {
				t.Fatalf("oversized body changed: len=%d want=%d", len(got), len(body))
			}
			if resp.Header.Get("Content-Encoding") != "" {
				t.Fatalf("oversized fallback must be identity: %v", resp.Header)
			}
			if encoded && (resp.Header.Get("Content-Length") != "" || resp.ContentLength != -1) {
				t.Fatalf("decoded oversized body retained compressed length: %v, length=%d", resp.Header, resp.ContentLength)
			}
		})
	}
}

func TestHubProxyPreservesHTMLRepresentationMetadata(t *testing.T) {
	for _, tc := range []struct {
		name         string
		method       string
		status       int
		rangeRequest bool
		contentRange string
	}{
		{name: "head", method: http.MethodHead, status: http.StatusOK},
		{name: "not-modified", method: http.MethodGet, status: http.StatusNotModified},
		{name: "no-content", method: http.MethodGet, status: http.StatusNoContent},
		{name: "partial", method: http.MethodGet, status: http.StatusPartialContent},
		{name: "range-request", method: http.MethodGet, status: http.StatusOK, rangeRequest: true},
		{name: "content-range", method: http.MethodGet, status: http.StatusOK, contentRange: "bytes 0-10/100"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/", nil)
			req = req.WithContext(withHubProxyTarget(req.Context(), &hubProxyTarget{mount: "/node/alpha"}))
			req.Header.Set("Accept-Encoding", "gzip")
			if tc.rangeRequest {
				req.Header.Set("Range", "bytes=0-10")
			}
			// Not a valid gzip body: these responses must never be decoded.
			body := io.NopCloser(strings.NewReader("untouched"))
			header := http.Header{
				"Content-Type":     []string{"text/html"},
				"Content-Encoding": []string{"gzip"},
				"Content-Length":   []string{"123"},
			}
			if tc.contentRange != "" {
				header.Set("Content-Range", tc.contentRange)
			}
			resp := &http.Response{Request: req, StatusCode: tc.status, Header: header, Body: body, ContentLength: 123}
			must.NoErr(t, hubRebaseProxyResponse(resp))
			defer resp.Body.Close()
			if resp.Body != body || resp.ContentLength != 123 || resp.Header.Get("Content-Length") != "123" || resp.Header.Get("Content-Encoding") != "gzip" {
				t.Fatalf("response representation was changed: %+v", resp)
			}
		})
	}
}

func TestHubProxyLeavesNonHTMLUntouched(t *testing.T) {
	const body = `data: {"x":"/chat"}` + "\n\n"
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, body)
	})

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha/v1/responses", nil))
	if rec.Body.String() != body {
		t.Errorf("SSE body rewritten: %q", rec.Body.String())
	}
}

func TestHubProxyRewritesLocation(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/chat/", http.StatusMovedPermanently)
	})

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha/chat", nil))
	if loc := rec.Header().Get("Location"); loc != "/node/alpha/" {
		t.Errorf("Location = %q, want /node/alpha/", loc)
	}
}

func TestHubRewriteLocationHeaderVariants(t *testing.T) {
	target := &hubProxyTarget{nodeID: "alpha", nodeName: "Alpha", scheme: "http", host: "127.0.0.1:8081", basePath: "/chat", mount: "/node/alpha"}
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"base root", "/chat", "/node/alpha"},
		{"base child", "/chat/files/a.png?download=1", "/node/alpha/files/a.png?download=1"},
		{"absolute same origin", "http://127.0.0.1:8081/chat/files/a.png?x=1#frag", "/node/alpha/files/a.png?x=1#frag"},
		{"out of base", "/login?next=/chat", "/node/alpha/login?next=/chat"},
		{"external absolute unchanged", "https://example.com/chat", "https://example.com/chat"},
		{"relative unchanged", "../login", "../login"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := &http.Response{Header: http.Header{"Location": []string{tc.in}}}
			hubRewriteLocationHeader(resp, target)
			if got := resp.Header.Get("Location"); got != tc.want {
				t.Fatalf("Location = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHubProxyUnknownNodeIs404(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), nil)
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/ghost/", nil))
	webtest.Status(t, rec, http.StatusNotFound)
}

func TestHubProxyRejectsEncodedSeparatorsAndTraversal(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), nil)
	for _, path := range []string{"/node/a%2fb/", "/node/alpha/..%2fetc"} {
		rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s status = %d, want 400", path, rec.Code)
		}
	}
	// Go's ServeMux redirects dot-dot paths to their cleaned form before the
	// handler runs; hit the handler directly to verify its own guard for
	// requests that bypass mux cleaning.
	rec := webtest.Serve(s.handleNodeProxy, httptest.NewRequest(http.MethodGet, "/node/alpha/../escape", nil))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("dot-dot status = %d, want 400", rec.Code)
	}
}

func TestHubStripHopByHopHeaders(t *testing.T) {
	h := http.Header{
		"Connection":          []string{"keep-alive, X-Remove"},
		"Keep-Alive":          []string{"timeout=5"},
		"Proxy-Authenticate":  []string{"Basic"},
		"Proxy-Authorization": []string{"Basic secret"},
		"Te":                  []string{"trailers"},
		"Trailer":             []string{"X-Trailer"},
		"Transfer-Encoding":   []string{"chunked"},
		"Upgrade":             []string{"websocket"},
		"X-Remove":            []string{"yes"},
		"X-Keep":              []string{"ok"},
	}
	hubStripHopByHopHeaders(h)
	for _, key := range []string{"Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade", "X-Remove"} {
		if h.Get(key) != "" {
			t.Fatalf("%s header survived: %q", key, h.Get(key))
		}
	}
	if h.Get("X-Keep") != "ok" {
		t.Fatalf("end-to-end header removed: %q", h.Get("X-Keep"))
	}
}

func TestHubBareNodePathRedirects(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {})
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/node/alpha?x=1", nil))
	webtest.Status(t, rec, http.StatusTemporaryRedirect)
	if loc := rec.Header().Get("Location"); loc != "/node/alpha/?x=1" {
		t.Errorf("Location = %q", loc)
	}
}

func TestHubNodesAPIIncludesBoundedSessionSummary(t *testing.T) {
	var sessionsAuth, resumedPath string
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat/healthz":
			io.WriteString(w, `{"status":"ok","agent":"alpha-agent","version":"v1","capabilities":["web"]}`)
		case "/chat/chat/1005":
			resumedPath = r.URL.Path
			io.WriteString(w, `{"route":"session"}`)
		case "/chat/v1/sessions/status":
			sessionsAuth = r.Header.Get("Authorization")
			type sess struct {
				ID             string `json:"id"`
				Number         int64  `json:"number"`
				ShortTitle     string `json:"short_title"`
				LongTitle      string `json:"long_title"`
				Pinned         bool   `json:"pinned,omitempty"`
				ActiveRun      bool   `json:"active_run,omitempty"`
				ActiveChildren bool   `json:"active_children,omitempty"`
				LastMessageAt  int64  `json:"last_message_at"`
				MessageCount   int    `json:"message_count"`
			}
			sessions := make([]sess, 0, 100)
			for i := 0; i < 100; i++ {
				sessions = append(sessions, sess{
					ID:            fmt.Sprintf("sess_%03d", i),
					Number:        int64(1000 + i),
					ShortTitle:    fmt.Sprintf("Session %03d", i),
					LastMessageAt: int64(1_800_000_000_000 - i),
					MessageCount:  i + 1,
				})
			}
			for i := 20; i < 24; i++ {
				sessions[i].Pinned = true
			}
			sessions[5].ID = "sess_busy"
			sessions[5].ShortTitle = "Busy session"
			sessions[5].ActiveRun = true
			sessions[6].ActiveChildren = true
			sessions[99].ActiveRun = true
			_ = json.NewEncoder(w).Encode(map[string]any{"sessions": sessions})
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	s := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{{
		ID:       "alpha",
		Name:     "Alpha",
		Source:   hub.SourceConfig,
		URL:      backend.URL,
		BasePath: "/chat",
		Token:    "node-token",
	}}}), nil)
	s.basePath = "/hub"

	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/hub/api/nodes", nil))
	webtest.Status(t, rec, http.StatusOK)
	if strings.Contains(rec.Body.String(), "node-token") {
		t.Fatal("node token leaked into /api/nodes response")
	}
	if sessionsAuth != "Bearer node-token" {
		t.Fatalf("sessions Authorization = %q, want node token injection", sessionsAuth)
	}

	var resp struct {
		Nodes []hubNodeView `json:"nodes"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	if len(resp.Nodes) != 1 {
		t.Fatalf("nodes = %+v", resp.Nodes)
	}
	n := resp.Nodes[0]
	if n.NewSessionPath != "/hub/node/alpha/?new=1" {
		t.Fatalf("new session path = %q", n.NewSessionPath)
	}
	if n.Sessions == nil {
		t.Fatalf("sessions summary missing: %+v", n)
	}
	if n.Sessions.CountLabel != "100+ sessions" || !n.Sessions.HasMore {
		t.Fatalf("session count = %q has_more=%v", n.Sessions.CountLabel, n.Sessions.HasMore)
	}
	if len(n.Sessions.Active) != 3 || n.Sessions.ActiveCount != 3 {
		t.Fatalf("active sessions = %+v active_count=%d", n.Sessions.Active, n.Sessions.ActiveCount)
	}
	// Active links must not be limited to the first two or the recent window.
	for i, number := range []int{1005, 1006, 1099} {
		if got, want := n.Sessions.Active[i].ResumePath, fmt.Sprintf("/hub/node/alpha/chat/%d", number); got != want {
			t.Fatalf("active[%d] resume path = %q, want %q", i, got, want)
		}
	}
	if n.Sessions.ResumePath != "/hub/node/alpha/chat/1005" {
		t.Fatalf("resume path = %q", n.Sessions.ResumePath)
	}
	if len(n.Sessions.Recent) != 4 || n.Sessions.Recent[0].ID != "sess_020" || n.Sessions.Recent[1].ID != "sess_000" {
		t.Fatalf("recent sessions = %+v", n.Sessions.Recent)
	}
	if n.Sessions.Recent[0].Number != 1020 || n.Sessions.Recent[0].ResumePath != "/hub/node/alpha/chat/1020" {
		t.Fatalf("recent session = %+v", n.Sessions.Recent[0])
	}

	resumeRec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, n.Sessions.ResumePath, nil))
	if resumeRec.Code != http.StatusOK || resumedPath != "/chat/chat/1005" {
		t.Fatalf("resume request status=%d backend path=%q body=%s", resumeRec.Code, resumedPath, resumeRec.Body.String())
	}
}

func TestHubNodeRecentSessionsPromotesPinsWithinRecentWindow(t *testing.T) {
	sessions := []hubNodeSessionView{
		{ID: "newest", LastMessageAt: 40},
		{ID: "recent-pin", LastMessageAt: 30, Pinned: true},
		{ID: "middle", LastMessageAt: 20},
		{ID: "oldest", LastMessageAt: 10},
		{ID: "old-pin", LastMessageAt: 5, Pinned: true},
	}

	got := hubNodeRecentSessions(sessions)
	want := []string{"recent-pin", "newest", "middle", "oldest"}
	if len(got) != len(want) {
		t.Fatalf("recent sessions = %+v", got)
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Fatalf("recent session %d = %q, want %q; all=%+v", i, got[i].ID, id, got)
		}
	}
}

func TestHubNodesAPIDoesNotLeakTokens(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","agent":"alpha-agent"}`)
	})
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/nodes", nil))
	webtest.Status(t, rec, http.StatusOK)
	if strings.Contains(rec.Body.String(), "tkn-123") {
		t.Fatal("node token leaked into /api/nodes response")
	}
	var resp struct {
		Nodes []hubNodeView `json:"nodes"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	if len(resp.Nodes) != 1 {
		t.Fatalf("nodes = %+v", resp.Nodes)
	}
	n := resp.Nodes[0]
	if !n.HasToken || n.ProxyPath != "/node/alpha/" {
		t.Errorf("node view = %+v", n)
	}
	if !n.Status.Reachable || n.Status.Agent != "alpha-agent" {
		t.Errorf("status = %+v, want reachable with agent", n.Status)
	}
}

func TestHubNodesAPIDiagnostics(t *testing.T) {
	webOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","capabilities":["web"]}`)
	}))
	defer webOnly.Close()
	jobs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok","capabilities":["web","jobs"]}`)
	}))
	defer jobs.Close()

	nodes := []hub.Node{
		{ID: "origin", Name: "Origin", Source: hub.SourceConfig, URL: jobs.URL, BasePath: "/chat", Token: "origin-token", Delegation: &hub.DelegationPolicy{Enabled: true, To: []string{"target"}, Workdir: "/work"}},
		{ID: "target", Name: "Target", Source: hub.SourceConfig, URL: webOnly.URL, BasePath: "/chat", Token: "target-token", Delegation: &hub.DelegationPolicy{Enabled: true, AcceptFrom: []string{"other"}, Workdir: "/work"}},
		{ID: "nowork", Name: "NoWork", Source: hub.SourceConfig, Connection: "reverse", BasePath: "/chat", Token: "nowork-token", Delegation: &hub.DelegationPolicy{Enabled: true}},
		{ID: "notoken", Name: "NoToken", Source: hub.SourceConfig, URL: jobs.URL, BasePath: "/chat"},
	}
	s := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: nodes}), nil)
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/nodes", nil))
	webtest.Status(t, rec, http.StatusOK)
	var resp struct {
		Nodes []hubNodeView `json:"nodes"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	byID := map[string]hubNodeView{}
	for _, n := range resp.Nodes {
		byID[n.ID] = n
	}
	assertDiagnosticCode(t, byID["nowork"], "reverse_disconnected")
	assertDiagnosticCode(t, byID["nowork"], "delegation_missing_workdir")
	assertDiagnosticCode(t, byID["notoken"], "missing_token")
	assertDiagnosticCode(t, byID["target"], "delegation_jobs_missing")
	assertDiagnosticCode(t, byID["origin"], "delegation_policy_mismatch")
}

func assertDiagnosticCode(t *testing.T, n hubNodeView, code string) {
	t.Helper()
	for _, d := range n.Diagnostics {
		if d.Code == code {
			return
		}
	}
	t.Fatalf("node %q diagnostics missing %q: %+v", n.ID, code, n.Diagnostics)
}

func TestHubIndexUsesStandaloneFrontendShell(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), nil)
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/", nil))
	body := rec.Body.String()
	for _, want := range []string{`id="root"`, `src="/dist/hub.js?v=`, `href="/dist/hub.css?v=`} {
		if !strings.Contains(body, want) {
			t.Fatalf("dashboard shell missing %q", want)
		}
	}
	for _, legacy := range []string{"node-diagnostics", "n.diagnostics", "fetch('api/nodes')"} {
		if strings.Contains(body, legacy) {
			t.Fatalf("dashboard shell retained legacy renderer %q", legacy)
		}
	}
}

func TestHubAddTestRemoveNodeFlow(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok"}`)
	}))
	defer backend.Close()

	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s := newHubServer(hub.NewRegistry(store), store)
	h := s.handler()

	// Test connection (does not persist).
	req := webtest.JSON(http.MethodPost, "/api/nodes/test",
		`{"url":"`+backend.URL+`/chat","token":"t"}`)
	rec := webtest.Serve(h.ServeHTTP, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"reachable":true`) {
		t.Fatalf("test status = %d body=%s", rec.Code, rec.Body.String())
	}

	// Add.
	req = webtest.JSON(http.MethodPost, "/api/nodes",
		`{"name":"Beta","url":"`+backend.URL+`/chat","token":"beta-token"}`)
	rec = webtest.Serve(h.ServeHTTP, req)
	webtest.Status(t, rec, http.StatusCreated, "add")
	if node, ok := s.registry.Lookup("beta"); !ok || node.Token != "beta-token" {
		t.Fatalf("added node not resolvable: %+v %v", node, ok)
	}

	// Remove.
	rec = webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodDelete, "/api/nodes/beta", nil))
	webtest.Status(t, rec, http.StatusOK, "remove")
	if _, ok := s.registry.Lookup("beta"); ok {
		t.Fatal("removed node still resolvable")
	}
}

func TestHubRejectsCrossSiteBrowserRequests(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("cross-site request reached backend")
	})
	req := httptest.NewRequest(http.MethodPost, "/node/alpha/v1/responses", strings.NewReader(`{}`))
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec := webtest.Serve(s.handler().ServeHTTP, req)
	webtest.Status(t, rec, http.StatusForbidden, "proxy cross-site")

	store := hub.NewStore(filepath.Join(t.TempDir(), "nodes.json"))
	s = newHubServer(hub.NewRegistry(store), store)
	req = webtest.JSON(http.MethodPost, "/api/nodes", `{"url":"http://127.0.0.1:1/chat"}`)
	req.Header.Set("Origin", "https://evil.example")
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	rec = webtest.Serve(s.handler().ServeHTTP, req)
	webtest.Status(t, rec, http.StatusForbidden, "api cross-site")
}

func TestHubIndexBranding(t *testing.T) {
	s := newHubServer(hub.NewRegistry(), hub.NewStore(filepath.Join(t.TempDir(), "nodes.json")))
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodGet, "/", nil))
	webtest.Status(t, rec, http.StatusOK)
	body := rec.Body.String()
	for _, want := range []string{
		"Hub - term-llm",
		`rel="icon"`,
		"data:image/svg+xml",
		`type="module" src="/dist/hub.js?v=`,
		`href="/dist/hub.css?v=`,
		`&#34;page&#34;:&#34;dashboard&#34;`,
		`&#34;canAddNodes&#34;:true`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("dashboard missing %q", want)
		}
	}
	if strings.Contains(body, "addNodeModal") {
		t.Error("dashboard shell retained legacy inline UI")
	}
}

func TestHubTransportNoEnvProxy(t *testing.T) {
	// The hub dials known node hosts directly; honoring HTTP_PROXY could
	// route a token-injected request through an external proxy and leak the
	// per-node token.
	if newHubTransport().Proxy != nil {
		t.Fatal("hub transport must not use an environment proxy")
	}
}

func TestHubNodeAPIClientDoesNotFollowRedirects(t *testing.T) {
	var redirected atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirected.Store(true)
		_, _ = w.Write([]byte(`{"id":"redirected"}`))
	}))
	defer target.Close()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/internal", http.StatusFound)
	}))
	defer backend.Close()

	node := hub.Node{ID: "alpha", URL: backend.URL, BasePath: "/chat", Token: "node-token"}
	s := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{node}}), nil)
	var out struct{ ID string }
	err := s.doNodeJSON(t.Context(), node, http.MethodPost, "/v2/jobs", map[string]string{"name": "demo"}, &out)
	if redirected.Load() {
		t.Fatal("node API client followed redirect to target server")
	}
	if err == nil || !strings.Contains(err.Error(), "HTTP 302") {
		t.Fatalf("doNodeJSON err = %v, want HTTP 302", err)
	}
}

func TestValidateHubBind(t *testing.T) {
	cases := []struct {
		host        string
		port        int
		requireAuth bool
		wantErr     bool
	}{
		{"127.0.0.1", 8090, false, false},
		{"localhost", 8090, false, false},
		{"::1", 8090, false, false},
		{"0.0.0.0", 8090, false, true},
		{"192.168.1.20", 8090, false, true},
		{"0.0.0.0", 8090, true, false},
		{"127.0.0.1", 0, true, true},
		{"127.0.0.1", 70000, true, true},
	}
	for _, tc := range cases {
		if err := validateHubBind(tc.host, tc.port, tc.requireAuth); (err != nil) != tc.wantErr {
			t.Errorf("validateHubBind(%q,%d,%v) err=%v wantErr=%v", tc.host, tc.port, tc.requireAuth, err, tc.wantErr)
		}
	}
}

func TestHubHeadDoesNotClobberContentLength(t *testing.T) {
	const body = `<base href="/chat/">`
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Content-Length", fmt.Sprintf("%d", len(body)))
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusOK)
			return
		}
		io.WriteString(w, body)
	})
	rec := webtest.Serve(s.handler().ServeHTTP, httptest.NewRequest(http.MethodHead, "/node/alpha/", nil))
	if cl := rec.Header().Get("Content-Length"); cl != fmt.Sprintf("%d", len(body)) {
		t.Errorf("HEAD Content-Length = %q, want %d", cl, len(body))
	}
}
