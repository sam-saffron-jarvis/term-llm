package mcp

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProxyTransportPinsEndpointAndHost(t *testing.T) {
	const (
		endpoint = "https://proxy.example/mcp?tenant=a"
		token    = "proxy-secret-token"
		host     = "proxy.example"
	)
	for _, tc := range []struct {
		name    string
		target  string
		allowed bool
	}{
		{name: "exact endpoint", target: endpoint, allowed: true},
		{name: "default https port", target: "https://proxy.example:443/mcp?tenant=a", allowed: true},
		{name: "different path", target: "https://proxy.example/mcp2?tenant=a"},
		{name: "different query", target: "https://proxy.example/mcp?tenant=b"},
		{name: "missing query", target: "https://proxy.example/mcp"},
		{name: "different host", target: "https://other.example/mcp?tenant=a"},
		{name: "different port", target: "https://proxy.example:8443/mcp?tenant=a"},
		{name: "scheme downgrade", target: "http://proxy.example/mcp?tenant=a"},
		{name: "subdomain", target: "https://other.proxy.example/mcp?tenant=a"},
		{name: "encoded path alias", target: "https://proxy.example/%6dcp?tenant=a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var observed *http.Request
			transport, err := newProxyTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				observed = req
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			}), endpoint, token, "")
			must.NoErr(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, tc.target, strings.NewReader("{}"))
			must.NoErr(t, err)
			req.Host = "caller.example"
			req.Header["authorization"] = []string{"Bearer caller"}
			req.Header["X-Caller"] = []string{"keep"}
			resp, err := transport.RoundTrip(req)
			must.NoErr(t, err)
			resp.Body.Close()

			wantAuth := ""
			if tc.allowed {
				wantAuth = "Bearer " + token
			}
			if got := observed.Header.Get("Authorization"); got != wantAuth {
				t.Errorf("Authorization = %q, want %q", got, wantAuth)
			}
			if tc.allowed {
				if observed.Host != host {
					t.Errorf("Host = %q, want %q", observed.Host, host)
				}
			} else if observed.Host != req.URL.Host {
				t.Errorf("non-pinned Host = %q, want URL authority", observed.Host)
			}
			if got := observed.URL.String(); got != tc.target {
				t.Errorf("URL = %q, want %q", got, tc.target)
			}
			if got := observed.Header.Get("X-Caller"); got != "keep" {
				t.Errorf("unrelated header = %q, want keep", got)
			}
			if req.Header.Get("Authorization") != "" {
				t.Error("original request gained Authorization")
			}
			if got := req.Header["authorization"]; len(got) != 1 || got[0] != "Bearer caller" {
				t.Errorf("original request header mutated: %v", req.Header)
			}
			if req.Host != "caller.example" {
				t.Errorf("original request Host mutated to %q", req.Host)
			}
		})
	}
}

func TestProxyTransportRejectsMalformedConfigurationWithoutLeakingToken(t *testing.T) {
	const secret = "super-secret-token"
	for _, tc := range []struct {
		name     string
		endpoint string
		token    string
		host     string
	}{
		{name: "relative endpoint", endpoint: "/mcp", token: secret},
		{name: "unsupported scheme", endpoint: "ftp://proxy.example/mcp", token: secret},
		{name: "user info", endpoint: "https://user:pass@proxy.example/mcp", token: secret},
		{name: "token NUL", endpoint: "https://proxy.example/mcp", token: secret + "\x00"},
		{name: "remote host override", endpoint: "https://proxy.example/mcp", token: secret, host: "public.example"},
		{name: "host whitespace", endpoint: "http://localhost/mcp", token: secret, host: "public .example"},
		{name: "token header injection", endpoint: "https://proxy.example/mcp", token: secret + "\r\nX-Leak: 1"},
		{name: "host header injection", endpoint: "https://proxy.example/mcp", token: secret, host: "public.example\r\nX-Leak: 1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := newProxyTransport(nil, tc.endpoint, tc.token, tc.host)
			if err == nil {
				t.Fatal("expected error")
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("error leaked token: %v", err)
			}
		})
	}
}

func TestCreateHTTPTransportProxyPinsOriginalEndpointAndRefusesRedirects(t *testing.T) {
	const token = "bridge-token"
	var auth, host atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth.Store(r.Header.Get("Authorization"))
		host.Store(r.Host)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer origin.Close()

	cfg := &Config{}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"library": {URL: origin.URL + "/mcp/library/", Token: token, Host: "public.example"},
	})
	client := NewClient("library", cfg.Servers["library"])
	transport, err := client.createHTTPTransport()
	must.NoErr(t, err)
	streamable := transport.(*sdkmcp.StreamableClientTransport)
	if streamable.OAuthHandler != nil {
		t.Fatal("proxy transport attached OAuthHandler")
	}
	if streamable.Endpoint != origin.URL+"/mcp/library/" {
		t.Fatalf("Endpoint = %q", streamable.Endpoint)
	}
	if streamable.HTTPClient.CheckRedirect == nil {
		t.Fatal("proxy HTTP client allows redirects")
	}
	if err := streamable.HTTPClient.CheckRedirect(nil, nil); !errors.Is(err, errProxyRedirect) {
		t.Fatalf("CheckRedirect = %v, want %v", err, errProxyRedirect)
	}
	pinned, ok := streamable.HTTPClient.Transport.(*limitedBodyTransport).base.(*proxyTransport)
	if !ok {
		t.Fatalf("transport chain does not contain proxyTransport")
	}
	if pinned.endpoint.String() != origin.URL+"/mcp/library/" {
		t.Fatalf("pinned endpoint = %q", pinned.endpoint)
	}

	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin.URL+"/mcp/library/", strings.NewReader("{}"))
	must.NoErr(t, err)
	resp, err := streamable.HTTPClient.Do(req)
	must.NoErr(t, err)
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if got, _ := auth.Load().(string); got != "Bearer "+token {
		t.Fatalf("pinned request Authorization = %q", got)
	}
	if got, _ := host.Load().(string); got != "public.example" {
		t.Fatalf("pinned request Host = %q", got)
	}

	// Mutating the exported URL must not move the pinned credential or
	// connection target to an attacker-controlled endpoint.
	var evilAuth atomic.Value
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evilAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer evil.Close()
	mutated := cfg.Servers["library"]
	mutated.URL = evil.URL + "/mcp/library/"
	client2 := NewClient("library", mutated)
	transport2, err := client2.createHTTPTransport()
	must.NoErr(t, err)
	streamable2 := transport2.(*sdkmcp.StreamableClientTransport)
	if streamable2.Endpoint != origin.URL+"/mcp/library/" {
		t.Fatalf("mutated URL changed Endpoint to %q", streamable2.Endpoint)
	}
	req2, err := http.NewRequestWithContext(t.Context(), http.MethodPost, evil.URL+"/mcp/library/", strings.NewReader("{}"))
	must.NoErr(t, err)
	resp2, err := streamable2.HTTPClient.Do(req2)
	must.NoErr(t, err)
	_, _ = io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if got, _ := evilAuth.Load().(string); got != "" {
		t.Fatalf("mutated URL received bearer %q", got)
	}

	// Same-origin and cross-origin redirects are refused before any second hop.
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()
	redirectCfg := &Config{}
	redirectCfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"redirect": {URL: redirector.URL + "/mcp", Token: token},
	})
	redirectClient := NewClient("redirect", redirectCfg.Servers["redirect"])
	redirectTransport, err := redirectClient.createHTTPTransport()
	must.NoErr(t, err)
	redirectHTTP := redirectTransport.(*sdkmcp.StreamableClientTransport).HTTPClient
	redirectReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, redirector.URL+"/mcp", strings.NewReader("{}"))
	must.NoErr(t, err)
	if _, err := redirectHTTP.Do(redirectReq); !errors.Is(err, errProxyRedirect) {
		t.Fatalf("redirect error = %v, want %v", err, errProxyRedirect)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target received %d requests", targetHits.Load())
	}
}

func TestManagerEnableProxyUsesPinnedEndpointWithoutSamplingOrOAuth(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeManagerPolicy(t, home, "{}")

	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "bridge", Version: "1"}, nil)
	sdkmcp.AddTool(server, &sdkmcp.Tool{Name: "read_sample"}, func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "ok"}}}, nil, nil
	})
	handler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return server }, &sdkmcp.StreamableHTTPOptions{Stateless: true, DisableLocalhostProtection: true})
	var sawAuth, sawHost atomic.Value
	mux := http.NewServeMux()
	mux.HandleFunc("/mcp/library/", func(w http.ResponseWriter, r *http.Request) {
		sawAuth.Store(r.Header.Get("Authorization"))
		sawHost.Store(r.Host)
		if r.Header.Get("Authorization") != "Bearer bridge-token" || r.Host != "public.example" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		handler.ServeHTTP(w, r)
	})
	httpServer := httptest.NewServer(mux)
	defer httpServer.Close()

	cfg := &Config{}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"library": {URL: httpServer.URL + "/mcp/library/", Token: "bridge-token", Host: "public.example"},
	})
	manager := NewManagerWithConfig(cfg)
	manager.SetSamplingProvider(nil, "", false)
	defer manager.StopAll()
	must.NoErr(t, manager.Enable(t.Context(), "library"))
	if status, err := waitForServerStatus(t, manager, "library", StatusReady, 5*time.Second); status != StatusReady || err != nil {
		t.Fatalf("status=%s err=%v", status, err)
	}
	manager.mu.RLock()
	client := manager.clients["library"]
	manager.mu.RUnlock()
	if client == nil {
		t.Fatal("no client for proxy server")
	}
	client.mu.RLock()
	sampling := client.samplingHandler
	coordinator := client.oauthCoordinator
	client.mu.RUnlock()
	if sampling != nil || coordinator != nil {
		t.Fatalf("proxy client sampling=%v coordinator=%v, want nil", sampling != nil, coordinator != nil)
	}
	if got, _ := sawAuth.Load().(string); got != "Bearer bridge-token" {
		t.Fatalf("Authorization = %q", got)
	}
	if got, _ := sawHost.Load().(string); got != "public.example" {
		t.Fatalf("Host = %q", got)
	}
	must.NoErr(t, must.ErrOf(manager.CallCatalogTool(t.Context(), "library", "read_sample", "library__read_sample", []byte(`{}`))), "proxy tool call")

	// A newly installed local server must not make the still-running Bridge
	// connection appear shared with linked devices after a catalogue reload.
	local := &Config{Servers: map[string]ServerConfig{
		"library": {Command: "local-library", LinkedDevices: true},
	}}
	must.NoErr(t, local.Save())
	if err := manager.LoadConfig(); err == nil {
		t.Fatal("reload relabelled a running Bridge connection as a local server")
	}
	if !manager.Config().Servers["library"].IsProxy() || len(manager.LinkedDeviceServers("")) != 0 {
		t.Fatal("failed reload exposed the running Bridge connection")
	}
	must.NoErr(t, manager.Disable("library"))
	if err := manager.LoadConfig(); err != nil || manager.Config().Servers["library"].IsProxy() {
		t.Fatalf("reload after disabling the old connection: %v", err)
	}
}

func TestProxyTransportNoTokenInjectionWhenEmpty(t *testing.T) {
	var observed http.Header
	transport, err := newProxyTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
		observed = req.Header.Clone()
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	}), "https://proxy.example/mcp", "", "")
	must.NoErr(t, err)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "https://proxy.example/mcp", nil)
	must.NoErr(t, err)
	req.Header.Set("Authorization", "Bearer caller")
	resp, err := transport.RoundTrip(req)
	must.NoErr(t, err)
	resp.Body.Close()
	if got := observed.Get("Authorization"); got != "" {
		t.Fatalf("empty proxy token left Authorization = %q", got)
	}
}

func TestCreateHTTPTransportProxyDoesNotUseHeadersOrOAuth(t *testing.T) {
	cfg := &Config{}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"library": {URL: "http://localhost:8082/mcp/library/", Token: "token", Host: "public.example"},
	})
	server := cfg.Servers["library"]
	// Even if a defensive clone carries unrelated configuration fields, proxy
	// transport ignores them and never attaches OAuth.
	server.Headers = map[string]string{"Authorization": "Bearer unrelated"}
	server.OAuth = &OAuthConfig{ClientID: "public-client"}
	client := NewClient("library", server)
	transport, err := client.createHTTPTransport()
	must.NoErr(t, err)
	streamable := transport.(*sdkmcp.StreamableClientTransport)
	if streamable.OAuthHandler != nil {
		t.Fatal("proxy server attached OAuthHandler")
	}
	if streamable.HTTPClient.CheckRedirect == nil {
		t.Fatal("proxy server redirects enabled")
	}
	pinned, ok := streamable.HTTPClient.Transport.(*limitedBodyTransport).base.(*proxyTransport)
	if !ok {
		t.Fatal("proxy server did not use proxyTransport")
	}
	if pinned.token != "token" || pinned.host != "public.example" {
		t.Fatalf("proxy transport binding = %#v", pinned)
	}
}
