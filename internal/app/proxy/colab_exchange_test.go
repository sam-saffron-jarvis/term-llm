package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

type colabRoundTripFunc func(*http.Request) (*http.Response, error)

func (f colabRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func colabTestTokenJSON(t *testing.T, refreshTok string) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"token":         "ya29.stale",
		"refresh_token": refreshTok,
		"token_uri":     "https://oauth2.googleapis.com/token",
		"client_id":     "764086051850-colab-test.apps.googleusercontent.com",
		"client_secret": "colab-test-secret",
	})
	must.NoErr(t, err)
	return string(b)
}

func TestColabTemplateConfigAllowlistAndUserSwitchReapproval(t *testing.T) {
	rawTemplate, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "proxy", "colab.yaml"))
	must.NoErr(t, err, "read examples/proxy/colab.yaml")
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "colab-token.json")
	must.NoErr(t, os.WriteFile(tokenFile, []byte(colabTestTokenJSON(t, "1//user-one")), 0600))
	cfgYAML := strings.ReplaceAll(string(rawTemplate), "/run/secrets/colab-token.json", tokenFile)
	cfgPath := filepath.Join(dir, "colab.yaml")
	must.NoErr(t, os.WriteFile(cfgPath, []byte(cfgYAML), 0600))

	initial := testService(t)
	opts := initial.opts
	must.NoErr(t, initial.Close())
	opts.ConfigFile = cfgPath
	s, err := Open(opts)
	must.NoErr(t, err, "open proxy with examples/proxy/colab.yaml")
	defer s.Close()

	var tokenCalls, colabCalls atomic.Int32
	origDefault := http.DefaultTransport
	mockRT := colabRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Host {
		case "oauth2.googleapis.com":
			if r.URL.Path != "/token" || r.Method != http.MethodPost {
				t.Errorf("unexpected oauth request: %s %s", r.Method, r.URL)
			}
			n := tokenCalls.Add(1)
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(`{"token_type":"Bearer","access_token":"ya29.minted-` + string(rune('0'+n)) + `","expires_in":3600}`)),
			}, nil
		case "colab.research.google.com":
			colabCalls.Add(1)
			if got := r.Header.Get("Authorization"); !strings.HasPrefix(got, "Bearer ya29.minted-") {
				t.Errorf("upstream did not receive exchanged bearer token: %q", got)
			}
			if r.URL.Path == "/tun/m/ccu-info" && r.URL.Query().Get("trigger_redirect") == "1" {
				return &http.Response{
					StatusCode: 302,
					Header:     http.Header{"Location": {"https://evil.example/steal"}},
					Body:       io.NopCloser(strings.NewReader("")),
				}, nil
			}
			return &http.Response{
				StatusCode: 200,
				Header:     http.Header{"Content-Type": {"application/json"}, "X-Echo": {"Bearer ya29.minted-1"}},
				Body:       io.NopCloser(strings.NewReader(")]}'\n{\"ok\":true}")),
			}, nil
		default:
			t.Errorf("unexpected outbound host: %s", r.URL.Host)
			return &http.Response{StatusCode: 500, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("unexpected"))}, nil
		}
	})
	http.DefaultTransport = mockRT
	t.Cleanup(func() { http.DefaultTransport = origDefault })
	s.transport.RegisterProtocol("https", mockRT)

	tok := caller(t, s, "colab")
	send := func(method, path string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/colab"+path, nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rr := webtest.Serve(s.ServeHTTP, req)
		return rr
	}

	// All four allowlisted Colab control endpoints succeed.
	for _, tc := range []struct {
		method, path string
		headers      map[string]string
	}{
		{"GET", "/tun/m/ccu-info?authuser=0", nil},
		{"GET", "/tun/m/assignments?authuser=0", nil},
		{"GET", "/tun/m/assign?nbh=abc&authuser=0", nil},
		{"POST", "/tun/m/assign?nbh=abc&authuser=0", map[string]string{"X-Goog-Colab-Token": "xsrf"}},
		{"GET", "/tun/m/unassign/m-s-abc123?authuser=0", nil},
		{"POST", "/tun/m/unassign/m-s-abc123?authuser=0", map[string]string{"X-Goog-Colab-Token": "xsrf"}},
	} {
		rr := send(tc.method, tc.path, tc.headers)
		if rr.Code != 200 {
			t.Fatalf("%s %s: status=%d body=%s", tc.method, tc.path, rr.Code, rr.Body.String())
		}
		if strings.Contains(rr.Header().Get("X-Echo"), "ya29.minted-") {
			t.Fatalf("upstream bearer leaked in response header: %q", rr.Header().Get("X-Echo"))
		}
	}
	if tokenCalls.Load() != 1 {
		t.Fatalf("expected 1 cached refresh exchange, got %d", tokenCalls.Load())
	}

	// Drive propagation, traversal, extra paths, and managed query params must be denied without upstream calls.
	beforeBlocked := colabCalls.Load()
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/tun/m/credentials-propagation/m-s-abc123", 403},
		{"POST", "/tun/m/credentials-propagation/m-s-abc123", 403},
		{"GET", "/tun/m/ccu-info/extra", 403},
		{"POST", "/tun/m/ccu-info", 403},
		{"POST", "/tun/m/assignments", 403},
		{"DELETE", "/tun/m/assign", 403},
		{"GET", "/tun/m/unassign/../credentials-propagation/m-s-abc123", 400},
		{"GET", "/tun/m/ccu-info?access_token=spoof", 400},
		{"GET", "/", 403},
	} {
		rr := send(tc.method, tc.path, nil)
		if rr.Code != tc.want {
			t.Errorf("%s %s: got %d, want %d (body=%s)", tc.method, tc.path, rr.Code, tc.want, rr.Body.String())
		}
	}
	if colabCalls.Load() != beforeBlocked {
		t.Fatalf("blocked requests reached upstream: %d", colabCalls.Load()-beforeBlocked)
	}

	// Upstream redirects are refused.
	if rr := send("GET", "/tun/m/ccu-info?trigger_redirect=1", nil); rr.Code != 502 || rr.Header().Get("X-Term-LLM-Proxy-Redirect") != "refused" {
		t.Fatalf("redirect not refused: code=%d header=%q", rr.Code, rr.Header().Get("X-Term-LLM-Proxy-Redirect"))
	}

	// Switching Google users (same client_id, different refresh_token) must revoke existing grant on reload.
	must.NoErr(t, os.WriteFile(tokenFile, []byte(colabTestTokenJSON(t, "1//user-two")), 0600))
	cookie, csrf := loginAdmin(t, s)
	webtest.Status(t, adminRequest(s, "POST", "reload", nil, cookie, csrf), 200, "reload after user switch")
	webtest.Status(t, send("GET", "/tun/m/ccu-info?authuser=0", nil), 401, "old grant survived Google user switch")
}

func TestColabImportMergeWithStoredSecret(t *testing.T) {
	rawTemplate, err := os.ReadFile(filepath.Join("..", "..", "..", "examples", "proxy", "colab.yaml"))
	must.NoErr(t, err, "read examples/proxy/colab.yaml")
	storedYAML := strings.ReplaceAll(string(rawTemplate), "file: /run/secrets/colab-token.json", "stored: colab-oauth")

	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{
		"name":   "colab-oauth",
		"format": "json",
		"value":  colabTestTokenJSON(t, "1//stored-user"),
	}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("store secret: %d %s", rr.Code, rr.Body.String())
	}
	_, apply := previewImport(t, s, cookie, csrf, "merge", storedYAML)
	webtest.Status(t, adminRequest(s, "POST", "import", apply, cookie, csrf), 200, "merge colab template")
	if s.snap.exchanges["colab"] == nil || len(s.snap.routes) != 1 || s.snap.routes[0].LocalPrefix != "/colab/" {
		t.Fatalf("unexpected imported colab snapshot: routes=%d exchanges=%d", len(s.snap.routes), len(s.snap.exchanges))
	}
	if s.snap.config.Providers["colab"].Label != "Google Colab" {
		t.Fatalf("unexpected provider label: %q", s.snap.config.Providers["colab"].Label)
	}
}
