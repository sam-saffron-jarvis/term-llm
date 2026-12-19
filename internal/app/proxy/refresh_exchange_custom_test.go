package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"gopkg.in/yaml.v3"
)

func customRefreshSecret(t *testing.T, refreshTok, tokenURL, allowedOrigin string) string {
	t.Helper()
	b, err := json.Marshal(map[string]string{
		"client_id": "custom-app", "client_secret": "custom-secret", "refresh_token": refreshTok,
		"token_url": tokenURL, "allowed_origin": allowedOrigin,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestCustomRefreshExchangeLifecycleScopeAndReapproval(t *testing.T) {
	var idpCalls atomic.Int32
	var lastScope, lastRefresh atomic.Value
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/oauth/token" {
			t.Errorf("unexpected idp request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(400)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			w.WriteHeader(400)
			return
		}
		if r.PostForm.Get("grant_type") != "refresh_token" || r.PostForm.Get("client_id") != "custom-app" || r.PostForm.Get("client_secret") != "custom-secret" {
			t.Errorf("unexpected form credentials: %v", r.PostForm)
			w.WriteHeader(400)
			return
		}
		lastScope.Store(r.PostForm.Get("scope"))
		lastRefresh.Store(r.PostForm.Get("refresh_token"))
		n := idpCalls.Add(1)
		fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"custom-access-%d","expires_in":3600}`, n)
	}))
	defer idp.Close()

	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Token") != "" || r.Header.Get("Authorization") != fmt.Sprintf("Bearer custom-access-%d", idpCalls.Load()) {
			t.Error("incorrect upstream credentials")
		}
		w.WriteHeader(200)
	}))
	defer up.Close()

	s := testService(t)
	exchangeTestTLS(t, s, idp, up)
	cookie, csrf := loginAdmin(t, s)

	// Reject partial pin secret before storage.
	partial := `{"client_id":"custom-app","refresh_token":"rt-1","token_url":"` + idp.URL + `/oauth/token"}`
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "bad-partial", "format": "json", "value": partial}, cookie, csrf); rr.Code != 400 {
		t.Fatalf("partial pin secret accepted: %d %s", rr.Code, rr.Body)
	}

	sec1 := customRefreshSecret(t, "rt-1", idp.URL+"/oauth/token", up.URL)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "custom-oauth", "format": "json", "value": sec1}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("store custom refresh secret: %d %s", rr.Code, rr.Body)
	}

	// Draft test with mismatched token_url or allowed_origin must fail without contacting IdP.
	for _, bad := range []exchange.Config{
		{Type: exchange.TypeRefreshToken, Secret: "custom-oauth", TokenURL: idp.URL + "/wrong", AllowedOrigin: up.URL},
		{Type: exchange.TypeRefreshToken, Secret: "custom-oauth", TokenURL: idp.URL + "/oauth/token", AllowedOrigin: "https://other.example.test"},
	} {
		rr := adminRequest(s, "POST", "exchanges/test", map[string]any{"exchange": bad}, cookie, csrf)
		if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"ok":false`) {
			t.Fatalf("mismatched draft test did not fail: %d %s", rr.Code, rr.Body)
		}
	}
	if idpCalls.Load() != 0 {
		t.Fatalf("mismatched draft test contacted IdP (%d calls)", idpCalls.Load())
	}

	// Matching draft test mints with scope, discards token, and never leaks secrets.
	exDef := exchange.Config{
		Type:          exchange.TypeRefreshToken,
		Secret:        "custom-oauth",
		TokenURL:      idp.URL + "/oauth/token",
		AllowedOrigin: up.URL,
		Scope:         "read",
	}
	rr := adminRequest(s, "POST", "exchanges/test", map[string]any{"exchange": exDef}, cookie, csrf)
	if rr.Code != 200 || !strings.Contains(rr.Body.String(), `"ok":true`) {
		t.Fatalf("matching draft test failed: %d %s", rr.Code, rr.Body)
	}
	if strings.Contains(rr.Body.String(), "rt-1") || strings.Contains(rr.Body.String(), "custom-secret") || strings.Contains(rr.Body.String(), "custom-access-") {
		t.Fatalf("draft test leaked secret material: %s", rr.Body)
	}
	if idpCalls.Load() != 1 || lastScope.Load() != "read" {
		t.Fatalf("unexpected draft mint: calls=%d scope=%q", idpCalls.Load(), lastScope.Load())
	}

	// Save exchange and bind relay route (reject wrong-origin route).
	if rr := adminRequest(s, "PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "custom-ex", "exchange": exDef}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("save exchange: %d %s", rr.Code, rr.Body)
	}
	if s.snap.exchanges["custom-ex"].Status().Cached {
		t.Fatal("draft test polluted live cache")
	}
	badCfg := relayConfig("https://other.example.test/api")
	badCfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "custom-ex", Prefix: "Bearer "}}
	if rr := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": badCfg.Routes, "providers": badCfg.Providers}, cookie, csrf); rr.Code != 400 {
		t.Fatalf("wrong-origin relay accepted: %d %s", rr.Code, rr.Body)
	}

	cfg := relayConfig(up.URL + "/api")
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "custom-ex", Prefix: "Bearer "}}
	if rr := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": cfg.Routes, "providers": cfg.Providers}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("save relay: %d %s", rr.Code, rr.Body)
	}

	tok := caller(t, s, "relay-route")
	for range 2 {
		if w := relayRequest(s, tok, "GET", "/posts.json", nil, nil); w.Code != 200 || idpCalls.Load() != 2 {
			t.Fatalf("live dispatch: code=%d, mints=%d", w.Code, idpCalls.Load())
		}
	}

	// Changing scope must revoke existing caller approval.
	exDef.Scope = "read write"
	if rr := adminRequest(s, "PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "custom-ex", "exchange": exDef}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("update scope: %d %s", rr.Code, rr.Body)
	}
	if w := relayRequest(s, tok, "GET", "/posts.json", nil, nil); w.Code != 401 {
		t.Fatalf("scope change did not revoke grant: code=%d", w.Code)
	}

	// Reapprove, dispatch with new scope, then replace secret with mismatched pin (rejected) and new refresh_token (revokes grant).
	tok = caller(t, s, "relay-route")
	if w := relayRequest(s, tok, "GET", "/posts.json", nil, nil); w.Code != 200 || lastScope.Load() != "read write" {
		t.Fatalf("scoped dispatch failed: code=%d scope=%q", w.Code, lastScope.Load())
	}
	mismatched := customRefreshSecret(t, "rt-2", idp.URL+"/other", up.URL)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "custom-oauth", "format": "json", "value": mismatched, "replace": true}, cookie, csrf); rr.Code != 400 {
		t.Fatalf("mismatched secret replacement accepted: %d %s", rr.Code, rr.Body)
	}
	sec2 := customRefreshSecret(t, "rt-2", idp.URL+"/oauth/token", up.URL)
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "custom-oauth", "format": "json", "value": sec2, "replace": true}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("replace refresh secret: %d %s", rr.Code, rr.Body)
	}
	if s.snap.exchanges["custom-ex"].Status().Cached {
		t.Fatal("secret replacement retained stale token cache")
	}
	if w := relayRequest(s, tok, "GET", "/posts.json", nil, nil); w.Code != 401 {
		t.Fatalf("refresh token change did not revoke grant: code=%d", w.Code)
	}
	tok = caller(t, s, "relay-route")
	if w := relayRequest(s, tok, "GET", "/posts.json", nil, nil); w.Code != 200 || lastRefresh.Load() != "rt-2" {
		t.Fatalf("rotated secret dispatch failed: code=%d refresh=%q", w.Code, lastRefresh.Load())
	}
}

func TestCustomRefreshExchangeUsage(t *testing.T) {
	const google, colab = "https://oauth2.googleapis.com/token", "https://colab.research.google.com"
	const custom, api = "https://idp.example/token", "https://api.example"
	for _, tc := range []struct {
		tokenURL, origin string
		wantSources      int
	}{
		{custom, api, 0}, {custom, colab, 0}, {google, api, 0}, {google, colab, 1},
	} {
		s := testService(t)
		cfg := relayConfig(tc.origin)
		cfg.Routes[0].Allow = []string{"GET =/tun/m/ccu-info"}
		cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "ex", Prefix: "Bearer "}}
		cfg.Exchanges = map[string]exchange.Config{"ex": {Type: exchange.TypeRefreshToken, Secret: "sec", TokenURL: tc.tokenURL, AllowedOrigin: tc.origin}}
		secret := customRefreshSecret(t, "rt", tc.tokenURL, tc.origin)
		configure(t, s, cfg, map[string]material{"sec": {Format: "json", Value: secret}})
		if got := len(s.nativeUsageSources()); got != tc.wantSources {
			t.Errorf("%s to %s: got %d usage sources, want %d", tc.tokenURL, tc.origin, got, tc.wantSources)
		}
	}
}

func TestCustomRefreshExchangeFileReload(t *testing.T) {
	// File-mode reload: mismatched secret pin fails closed and preserves active grant; matching rotation revokes grant.
	initial := testService(t)
	opts := initial.opts
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	secPath := filepath.Join(dir, "custom-refresh.json")
	const tokenURL = "https://idp.example.test/token"
	const origin = "https://api.example.test"
	if err := os.WriteFile(secPath, []byte(customRefreshSecret(t, "rt-file-1", tokenURL, origin)), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := relayConfig(origin)
	cfg.Secrets = map[string]SecretRef{"custom": {Format: "json", File: secPath}}
	cfg.Exchanges = map[string]exchange.Config{"custom": {
		Type: exchange.TypeRefreshToken, Secret: "custom", TokenURL: tokenURL, AllowedOrigin: origin, Scope: "s1",
	}}
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "custom", Prefix: "Bearer "}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConfigFile = filepath.Join(dir, "proxy.yaml")
	if err := os.WriteFile(opts.ConfigFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	tok := caller(t, s, "relay-route")
	cookie, csrf := loginAdmin(t, s)

	// Corrupt secret pin on disk: reload must fail and keep existing grant authorized.
	if err := os.WriteFile(secPath, []byte(customRefreshSecret(t, "rt-file-2", "https://evil.example.test/token", origin)), 0600); err != nil {
		t.Fatal(err)
	}
	if rr := adminRequest(s, "POST", "reload", nil, cookie, csrf); rr.Code != 400 {
		t.Fatalf("reload accepted mismatched pin: %d %s", rr.Code, rr.Body)
	}
	if _, err := s.store.authorize(tok, s.snap.routes[0]); err != nil {
		t.Fatalf("failed reload dropped active grant: %v", err)
	}

	// Rotate refresh_token with matching pins: reload succeeds and revokes old grant.
	if err := os.WriteFile(secPath, []byte(customRefreshSecret(t, "rt-file-2", tokenURL, origin)), 0600); err != nil {
		t.Fatal(err)
	}
	if rr := adminRequest(s, "POST", "reload", nil, cookie, csrf); rr.Code != 200 {
		t.Fatalf("valid reload failed: %d %s", rr.Code, rr.Body)
	}
	if _, err := s.store.authorize(tok, s.snap.routes[0]); err == nil {
		t.Fatal("reload after refresh_token rotation preserved old grant")
	}
}
