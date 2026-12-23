package proxy

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/debugheaders"
	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/providerhealth"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
)

func exchangeTestTLS(t *testing.T, s *Service, servers ...*httptest.Server) {
	t.Helper()
	pool := x509.NewCertPool()
	for _, srv := range servers {
		pool.AddCert(srv.Certificate())
	}
	tlsCfg := &tls.Config{RootCAs: pool}
	s.transport.TLSClientConfig = tlsCfg.Clone()
	orig := http.DefaultTransport
	tr := orig.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg.Clone()
	http.DefaultTransport = tr
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		http.DefaultTransport = orig
	})
}

func exchangeRelaySetup(t *testing.T, idpHandler, upHandler http.HandlerFunc, slots ...string) (*Service, *httptest.Server, *httptest.Server, *http.Cookie, string) {
	t.Helper()
	s := testService(t)
	idp := httptest.NewTLSServer(idpHandler)
	t.Cleanup(idp.Close)
	up := httptest.NewTLSServer(upHandler)
	t.Cleanup(up.Close)
	exchangeTestTLS(t, s, idp, up)
	cookie, csrf := loginAdmin(t, s)

	put := func(method, path string, in any) {
		t.Helper()
		rr := adminRequest(s, method, path, in, cookie, csrf)
		if rr.Code != 200 {
			t.Fatalf("%s %s: HTTP %d %s", method, path, rr.Code, rr.Body)
		}
	}
	put("PUT", "secrets", map[string]any{"name": "signing", "value": exchangeTestKey(t, "svc-one"), "format": "json"})
	def := exchange.Config{
		Type: "oauth2_jwt_bearer", Secret: "signing", TokenURL: idp.URL + "/token", AllowedOrigin: up.URL,
		Signing: exchange.Signing{Algorithm: "RS256", KeyField: "rsa"},
		Claims:  exchange.Claims{IssuerField: "issuer", Audience: idp.URL + "/token"},
		Scope:   "reports.read",
	}
	put("PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "reports", "exchange": def})
	cfg := relayConfig(up.URL+"/api", slots...)
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "reports", Prefix: "Bearer "}}
	cfg.Routes[0].RequestIDHeader = "X-Upstream-Req-ID"
	put("PUT", "config", map[string]any{"revision": s.snap.revision, "routes": cfg.Routes, "providers": cfg.Providers})
	return s, idp, up, cookie, csrf
}

func TestExchangeRuntimeDispatchAdmission401AndNoRetry(t *testing.T) {
	var mints, upCalls atomic.Int32
	var upStatus atomic.Int32
	upStatus.Store(200)
	var lastAuth atomic.Value
	lastAuth.Store("")

	s, _, up, _, _ := exchangeRelaySetup(t,
		func(w http.ResponseWriter, r *http.Request) {
			n := mints.Add(1)
			fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"minted-secret-%d","expires_in":3600}`, n)
		},
		func(w http.ResponseWriter, r *http.Request) {
			upCalls.Add(1)
			lastAuth.Store(r.Header.Get("Authorization"))
			if r.Header.Get("X-Relay-Token") != "" {
				t.Error("caller token leaked to upstream")
			}
			if r.URL.Path == "/api/t/redir" {
				http.Redirect(w, r, "https://evil.example.test/steal", 302)
				return
			}
			w.WriteHeader(int(upStatus.Load()))
			io.WriteString(w, "ok")
		},
	)
	c := s.snap.config
	c.Routes[0].RateLimitPerMinute = new(5)
	configure(t, s, c, s.snap.secrets)
	token := caller(t, s, "relay-route")

	// Denied and malformed requests must never mint.
	if w := relayRequest(s, "wrong-token", "GET", "/posts.json", nil, nil); w.Code != 401 {
		t.Fatalf("bad caller: %d", w.Code)
	}
	if w := relayRequest(s, token, "DELETE", "/posts.json", nil, nil); w.Code != 403 {
		t.Fatalf("policy denied: %d", w.Code)
	}
	if w := relayRequest(s, token, "GET", "/posts.json?authorization=spoof", nil, nil); w.Code != 400 {
		t.Fatalf("managed query param: %d", w.Code)
	}
	if w := relayRequest(s, token, "GET", "/posts.json?access_token=spoof", nil, nil); w.Code != 400 {
		t.Fatalf("access_token query param: %d", w.Code)
	}
	if w := relayRequest(s, token, "POST", "/posts.json", strings.NewReader("x"), func(r *http.Request) {
		r.Header["Authorization"] = []string{"a", "b"}
	}); w.Code != 400 {
		t.Fatalf("duplicate Authorization header: %d", w.Code)
	}
	if w := relayRequest(s, token, "POST", "/posts.json", strings.NewReader("x"), func(r *http.Request) {
		r.Header.Set("Authorization", "a")
		r.ContentLength = -1
		r.Trailer = http.Header{"Authorization": nil}
		r.Body = &relayEOFBody{Reader: strings.NewReader("x"), finish: func() { r.Trailer.Add("Authorization", "b") }}
	}); w.Code != 400 {
		t.Fatalf("duplicate Authorization trailer: %d", w.Code)
	}
	if mints.Load() != 0 || upCalls.Load() != 0 {
		t.Fatalf("pre-admission rejections minted (%d) or dispatched (%d)", mints.Load(), upCalls.Load())
	}

	// Admitted requests mint once, strip spoofed Authorization, and cache the token.
	for range 2 {
		w := relayRequest(s, token, "GET", "/posts.json", nil, func(r *http.Request) {
			r.Header.Set("Authorization", "Bearer caller-spoof")
		})
		if w.Code != 200 || lastAuth.Load().(string) != "Bearer minted-secret-1" {
			t.Fatalf("admitted call: %d auth=%q", w.Code, lastAuth.Load())
		}
	}
	if mints.Load() != 1 || upCalls.Load() != 2 {
		t.Fatalf("expected 1 cached mint across 2 calls: mints=%d up=%d", mints.Load(), upCalls.Load())
	}
	if providers, _ := adminProviderMap(t, s); providers["relay-api"].Status != "green" {
		t.Fatalf("expected green after 200: %+v", providers["relay-api"])
	}

	// Upstream 302 redirect is refused, never followed.
	if w := relayRequest(s, token, "GET", "/t/redir", nil, nil); w.Code != 502 || w.Header().Get("X-Term-LLM-Proxy-Redirect") != "refused" {
		t.Fatalf("redirect not refused: %d %+v", w.Code, w.Header())
	}

	// Upstream 401 invalidates cache with NO retry and marks provider red.
	upStatus.Store(401)
	if w := relayRequest(s, token, "GET", "/posts.json", nil, nil); w.Code != 401 {
		t.Fatalf("expected forwarded 401, got %d", w.Code)
	}
	if upCalls.Load() != 4 || mints.Load() != 1 || s.snap.exchanges["reports"].Status().Cached {
		t.Fatalf("401 retried or kept stale cache: up=%d mints=%d cached=%v", upCalls.Load(), mints.Load(), s.snap.exchanges["reports"].Status().Cached)
	}
	if providers, _ := adminProviderMap(t, s); providers["relay-api"].Status != "red" || !strings.Contains(providers["relay-api"].Reason, "401") {
		t.Fatalf("expected red 401 status: %+v", providers["relay-api"])
	}

	// Rate-limited request must not mint a replacement token.
	if w := relayRequest(s, token, "GET", "/posts.json", nil, nil); w.Code != 429 {
		t.Fatalf("expected 429 rate limit, got %d", w.Code)
	}
	if mints.Load() != 1 {
		t.Fatalf("rate-limited request triggered mint: %d", mints.Load())
	}

	// Lift rate limit; next admitted call mints a fresh token and restores green.
	c = s.snap.config
	c.Routes[0].RateLimitPerMinute = nil
	configure(t, s, c, s.snap.secrets)
	upStatus.Store(200)
	if w := relayRequest(s, token, "GET", "/posts.json", nil, nil); w.Code != 200 || lastAuth.Load().(string) != "Bearer minted-secret-2" {
		t.Fatalf("recovery after 401: %d auth=%q", w.Code, lastAuth.Load())
	}
	if providers, _ := adminProviderMap(t, s); providers["relay-api"].Status != "green" {
		t.Fatalf("expected green recovery: %+v", providers["relay-api"])
	}
	_ = up
}

func TestExchangeDryRunNeverMintsAndEnforcesApproval(t *testing.T) {
	var mints, upCalls atomic.Int32
	s, idp, up, cookie, csrf := exchangeRelaySetup(t,
		func(w http.ResponseWriter, r *http.Request) {
			mints.Add(1)
			fmt.Fprint(w, `{"token_type":"Bearer","access_token":"minted-once","expires_in":3600}`)
		},
		func(w http.ResponseWriter, r *http.Request) {
			upCalls.Add(1)
			io.WriteString(w, r.Header.Get("Api-Username"))
		},
		"Api-Username",
	)
	client := relayClient(t, s, "Alice", "alice")

	// Dry-run preview must never mint or call upstream.
	w := adminRequest(s, "POST", "providers/relay-api/preview", map[string]string{
		"client_id": client.Caller.ID, "method": "GET", "path": "/posts.json",
	}, cookie, csrf)
	out := proxyResponse[forwardhttp.Preview](t, w, 200)
	if !out.Allowed || out.ManagedHeaders["Authorization"] != "Bearer <exchange: reports>" || out.ManagedHeaders["Api-Username"] != "alice" {
		t.Fatalf("unexpected dry-run preview: %+v", out)
	}
	if mints.Load() != 0 || upCalls.Load() != 0 {
		t.Fatalf("dry run minted (%d) or contacted upstream (%d)", mints.Load(), upCalls.Load())
	}

	// Key rotation keeping the same issuer preserves grant.
	if rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "signing", "value": exchangeTestKey(t, "svc-one"), "format": "json", "replace": true}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("rotate same issuer: %d %s", rr.Code, rr.Body)
	}
	if rr := relayRequest(s, client.Token, "GET", "/posts.json", nil, nil); rr.Code != 200 || rr.Body.String() != "alice" || mints.Load() != 1 {
		t.Fatalf("same-issuer rotation broke grant: %d %q mints=%d", rr.Code, rr.Body, mints.Load())
	}

	// A scope change keeps the grant and mints a token with the new scope.
	changed := exchange.Config{
		Type: "oauth2_jwt_bearer", Secret: "signing", TokenURL: idp.URL + "/token", AllowedOrigin: up.URL,
		Signing: exchange.Signing{Algorithm: "RS256", KeyField: "rsa"},
		Claims:  exchange.Claims{IssuerField: "issuer", Audience: idp.URL + "/token"},
		Scope:   "reports.write",
	}
	if rr := adminRequest(s, "PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "reports", "exchange": changed}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("update scope: %d %s", rr.Code, rr.Body)
	}
	if rr := relayRequest(s, client.Token, "GET", "/posts.json", nil, nil); rr.Code != 200 || rr.Body.String() != "alice" || mints.Load() != 2 {
		t.Fatalf("scope change broke grant: %d %q mints=%d", rr.Code, rr.Body, mints.Load())
	}

	// Without approval, client request, preview, and saved test must not mint.
	if rr := adminRequest(s, "PUT", "callers", map[string]any{"id": client.Caller.ID, "revision": s.snap.revision, "provider_changes": []map[string]any{
		{"id": "relay-api", "approved": false},
	}}, cookie, csrf); rr.Code != 200 {
		t.Fatalf("remove approval: %d %s", rr.Code, rr.Body)
	}
	if rr := relayRequest(s, client.Token, "GET", "/posts.json", nil, nil); rr.Code != 401 {
		t.Fatalf("unapproved client admitted: %d", rr.Code)
	}
	prev := proxyResponse[forwardhttp.Preview](t, adminRequest(s, "POST", "providers/relay-api/preview", map[string]string{
		"client_id": client.Caller.ID, "method": "GET", "path": "/posts.json",
	}, cookie, csrf), 200)
	if prev.Allowed || prev.Reason != "needs_approval" {
		t.Fatalf("preview did not report needs_approval: %+v", prev)
	}
	testRes := proxyResponse[providercheck.Result](t, adminRequest(s, "POST", "providers/relay-api/test", map[string]any{
		"path": "/posts.json", "client_id": client.Caller.ID,
	}, cookie, csrf), 200)
	if testRes.OK || !strings.Contains(testRes.Message, "approved") {
		t.Fatalf("saved test accepted unapproved client: %+v", testRes)
	}
	if mints.Load() != 2 {
		t.Fatalf("unapproved paths minted token: %d", mints.Load())
	}
}

func TestExchangeNeverLeaksToHistoryDebugOrErrors(t *testing.T) {
	const minted = "exchanged-live-token-NEVER-LEAK-98765"
	var failIdP atomic.Bool
	s, _, _, cookie, csrf := exchangeRelaySetup(t,
		func(w http.ResponseWriter, r *http.Request) {
			if failIdP.Load() {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"private-idp-stack-trace"}`)
				return
			}
			fmt.Fprintf(w, `{"token_type":"Bearer","access_token":%q,"expires_in":3600}`, minted)
		},
		func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer "+minted {
				t.Errorf("wrong auth at upstream: %q", r.Header.Get("Authorization"))
			}
			// Adversarially echo the minted token into response headers.
			w.Header().Set("X-Upstream-Req-ID", "req-"+minted)
			w.Header().Set("Content-Type", "application/json; echo="+minted)
			w.Header().Set("WWW-Authenticate", "Bearer "+minted)
			w.Header().Set("Trailer", "X-Example")
			w.WriteHeader(200)
			io.WriteString(w, `{"echo":"`+minted+`"}`)
			w.Header().Set("X-Example", minted)
		},
	)
	enableDebugAdmin(t, s, cookie, csrf)
	token := caller(t, s, "relay-route")

	w := relayRequest(s, token, "GET", "/posts.json", nil, nil)
	id := w.Header().Get("X-Term-LLM-Proxy-Request-ID")
	if w.Code != 200 || id == "" {
		t.Fatalf("dispatch failed: %d %s", w.Code, w.Body)
	}

	if strings.Contains(fmt.Sprint(w.Header(), w.Result().Trailer), minted) {
		t.Fatal("credential reflected in relay response headers or trailers")
	}
	if _, err := os.Stat(filepath.Join(s.payloadDebug.root, id, "response.body")); !os.IsNotExist(err) {
		t.Fatal("exchange-backed response must not be persisted by debug captures")
	}

	// Request history and export must not contain the minted token or signing material.
	for _, endpoint := range []string{"requests?id=" + id, "requests/export?id=" + id} {
		rr := adminRequest(s, "GET", endpoint, nil, cookie, csrf)
		if rr.Code != 200 {
			t.Fatalf("%s: %d %s", endpoint, rr.Code, rr.Body)
		}
		for _, forbidden := range []string{minted, "NEVER-LEAK", "PRIVATE KEY", "sensitive-content", token} {
			if strings.Contains(rr.Body.String(), forbidden) {
				t.Fatalf("%s leaked %q", endpoint, forbidden)
			}
		}
	}
	records, _, err := s.store.records(url.Values{"id": {id}}, 1)
	if err != nil || len(records) != 1 || records[0].UpstreamID != "req-[redacted]" {
		t.Fatalf("UpstreamID not redacted: %+v %v", records, err)
	}

	// Debug captures (including manifest and upstream-request.headers) must not contain even a prefix of the minted token.
	for _, file := range []string{debugheaders.Request, debugheaders.UpstreamRequest, debugheaders.UpstreamResponse} {
		out := adminRequest(s, "GET", "debug/captures/"+id+"/"+file, nil, cookie, csrf)
		var preview struct{ Content string }
		if err := json.Unmarshal(out.Body.Bytes(), &preview); err != nil || out.Code != 200 {
			t.Fatalf("preview %s: %d %v", file, out.Code, err)
		}
		for _, forbidden := range []string{minted, minted[:6], "NEVER-LEAK", "PRIVATE KEY", token} {
			if strings.Contains(preview.Content, forbidden) {
				t.Fatalf("debug %s leaked %q: %s", file, forbidden, preview.Content)
			}
		}
		if file == debugheaders.UpstreamRequest {
			var headers debugheaders.Summary
			if err := json.Unmarshal([]byte(preview.Content), &headers); err != nil {
				t.Fatal(err)
			}
			if got := debugTestHeader(headers, "Authorization"); got.Name != "" || headers.AuthorizationScheme != "" {
				t.Fatalf("upstream-request.headers should not contain exchange placeholder or token: %+v", headers)
			}
		}
	}
	manifestBytes, err := os.ReadFile(filepath.Join(s.payloadDebug.root, id, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(manifestBytes), minted) || !strings.Contains(string(manifestBytes), "[redacted]") {
		t.Fatalf("debug manifest leaked echoed token: %s", manifestBytes)
	}

	// Exchange mint failure fails closed with safe 502, not_dispatched outcome, and red provider status.
	s.snap.exchanges["reports"].Invalidate(minted)
	failIdP.Store(true)
	failResp := relayRequest(s, token, "GET", "/posts.json", nil, nil)
	if failResp.Code != 502 || strings.Contains(failResp.Body.String(), "private-idp-stack-trace") || !strings.Contains(failResp.Body.String(), "credential exchange unavailable") {
		t.Fatalf("unexpected exchange failure response: %d %q", failResp.Code, failResp.Body)
	}
	failID := failResp.Header().Get("X-Term-LLM-Proxy-Request-ID")
	records, _, err = s.store.records(url.Values{"id": {failID}}, 1)
	if err != nil || len(records) != 1 || records[0].Outcome != "not_dispatched" {
		t.Fatalf("expected not_dispatched outcome: %+v %v", records, err)
	}
	if providers, _ := adminProviderMap(t, s); providers["relay-api"].Status != "red" || providers["relay-api"].Reason != "Credential exchange failed: token endpoint: HTTP 400 (invalid_grant)" {
		t.Fatalf("expected red exchange-failed status: %+v", providers["relay-api"])
	}
}

func TestExchangeProviderTestAndDraftIsolation(t *testing.T) {
	var mints, upCalls atomic.Int32
	var idpFail atomic.Bool
	var upStatus atomic.Int32
	upStatus.Store(204)

	s, _, up, cookie, csrf := exchangeRelaySetup(t,
		func(w http.ResponseWriter, r *http.Request) {
			n := mints.Add(1)
			if idpFail.Load() {
				w.WriteHeader(400)
				io.WriteString(w, `{"error":"invalid_grant","error_description":"never-show-this"}`)
				return
			}
			fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"test-tok-%d","expires_in":3600}`, n)
		},
		func(w http.ResponseWriter, r *http.Request) {
			upCalls.Add(1)
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer test-tok-") {
				t.Errorf("missing exchanged bearer on test GET: %q", r.Header.Get("Authorization"))
			}
			w.WriteHeader(int(upStatus.Load()))
		},
	)

	// 1. Draft test for a new relay succeeds without touching live exchange cache, and RememberDraft makes create start green.
	draftRoute := relayConfig(up.URL + "/draft").Routes[0]
	draftRoute.Name, draftRoute.Provider, draftRoute.LocalPrefix = "draft-relay", "draft-relay", "/draft-relay/"
	draftRoute.SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "reports", Prefix: "Bearer "}}
	draftCreate := providerCreateInput{Family: "relay", Name: "draft-relay", Route: &draftRoute}
	w := adminRequest(s, "POST", "provider-test", map[string]any{
		"revision": s.snap.revision, "draft": providerplan.Draft{Create: &draftCreate}, "path": "/posts.json",
	}, cookie, csrf)
	if got := proxyResponse[providercheck.Result](t, w, 200); !got.OK || got.Status != 204 {
		t.Fatalf("draft create test failed: %+v", got)
	}
	if s.snap.exchanges["reports"].Status().Cached || s.snap.exchanges["reports"].Status().LastError != "" {
		t.Fatalf("draft test mutated live exchange cache: %+v", s.snap.exchanges["reports"].Status())
	}
	draftCreate.Revision = s.snap.revision
	if w := adminRequest(s, "POST", "providers", draftCreate, cookie, csrf); w.Code != 201 {
		t.Fatalf("create after draft test: %d %s", w.Code, w.Body)
	}
	if providers, _ := adminProviderMap(t, s); providers["draft-relay"].Status != "green" || providers["draft-relay"].LastSuccessSource != "test" {
		t.Fatalf("new exchange relay did not inherit draft test: %+v", providers["draft-relay"])
	}

	// 2. Draft test failure must NOT set LastError on live exchange or turn live provider red.
	idpFail.Store(true)
	edit := s.snap.config.Routes[0]
	edit.Allow = append(append([]string(nil), edit.Allow...), "GET =/extra")
	w = adminRequest(s, "POST", "provider-test", map[string]any{
		"revision": s.snap.revision, "draft": providerplan.Draft{Route: &edit, Replace: edit.Name}, "path": "/extra",
	}, cookie, csrf)
	failDraft := proxyResponse[providercheck.Result](t, w, 200)
	if failDraft.OK || !strings.Contains(failDraft.Message, "Credential exchange failed: token endpoint: HTTP 400 (invalid_grant)") || strings.Contains(w.Body.String(), "never-show-this") {
		t.Fatalf("unexpected draft exchange failure: %+v (%s)", failDraft, w.Body)
	}
	if s.snap.exchanges["reports"].Status().LastError != "" {
		t.Fatalf("draft failure polluted live exchange status: %+v", s.snap.exchanges["reports"].Status())
	}

	// 3. Draft test with disallowed path or wrong origin never mints.
	beforeMints := mints.Load()
	w = adminRequest(s, "POST", "provider-test", map[string]any{
		"revision": s.snap.revision, "draft": providerplan.Draft{Route: &edit, Replace: edit.Name}, "path": "/blocked",
	}, cookie, csrf)
	if got := proxyResponse[providercheck.Result](t, w, 200); got.OK || !strings.Contains(got.Message, "Not sent") {
		t.Fatalf("disallowed draft GET: %+v", got)
	}
	wrongOrigin := edit
	wrongOrigin.Upstream = "https://other.example.test/api"
	w = adminRequest(s, "POST", "provider-test", map[string]any{
		"revision": s.snap.revision, "draft": providerplan.Draft{Route: &wrongOrigin, Replace: edit.Name}, "path": "/posts.json",
	}, cookie, csrf)
	if w.Code != 400 || mints.Load() != beforeMints {
		t.Fatalf("wrong-origin draft accepted or minted: code=%d mints=%d", w.Code, mints.Load()-beforeMints)
	}

	// 4. Saved provider test succeeds, populates live cache, and invalidates on upstream 401 without retry.
	idpFail.Store(false)
	w = adminRequest(s, "POST", "providers/relay-api/test", map[string]string{"path": "/posts.json"}, cookie, csrf)
	savedReply := proxyResponse[struct {
		providercheck.Result
		Health providerhealth.Summary `json:"health"`
	}](t, w, 200)
	if !savedReply.OK || savedReply.Status != 204 || savedReply.Health.Status != "green" || !s.snap.exchanges["reports"].Status().Cached {
		t.Fatalf("saved relay test: %+v status=%+v", savedReply, s.snap.exchanges["reports"].Status())
	}
	upStatus.Store(401)
	beforeUp := upCalls.Load()
	w = adminRequest(s, "POST", "providers/relay-api/test", map[string]string{"path": "/posts.json"}, cookie, csrf)
	unauthReply := proxyResponse[providercheck.Result](t, w, 200)
	if unauthReply.OK || unauthReply.Status != 401 || upCalls.Load() != beforeUp+1 || s.snap.exchanges["reports"].Status().Cached {
		t.Fatalf("saved 401 test retried or left cache: %+v up=%d cached=%v", unauthReply, upCalls.Load()-beforeUp, s.snap.exchanges["reports"].Status().Cached)
	}

	// 5. Saved provider test when IdP fails returns safe error and marks live health red.
	idpFail.Store(true)
	w = adminRequest(s, "POST", "providers/relay-api/test", map[string]string{"path": "/posts.json"}, cookie, csrf)
	errReply := proxyResponse[struct {
		providercheck.Result
		Health providerhealth.Summary `json:"health"`
	}](t, w, 200)
	if errReply.OK || !strings.Contains(errReply.Message, "Credential exchange failed: token endpoint: HTTP 400 (invalid_grant)") || errReply.Health.Status != "red" || strings.Contains(w.Body.String(), "never-show-this") {
		t.Fatalf("saved IdP error test: %+v (%s)", errReply, w.Body)
	}
}
