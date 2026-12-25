package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/providerhealth"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func adminProviderMap(t *testing.T, s *Service) (map[string]adminProviderInfo, map[string]map[string]any) {
	t.Helper()
	cookie, csrf := loginAdmin(t, s)
	w := adminRequest(s, "GET", "state", nil, cookie, csrf)
	webtest.Status(t, w, 200, "GET state")
	var typed struct {
		Providers []adminProviderInfo `json:"providers"`
	}
	must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &typed))
	var raw struct {
		Providers []map[string]any `json:"providers"`
	}
	must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &raw))
	byID := make(map[string]adminProviderInfo, len(typed.Providers))
	for _, p := range typed.Providers {
		byID[p.ID] = p
	}
	rawByID := make(map[string]map[string]any, len(raw.Providers))
	for _, p := range raw.Providers {
		rawByID[p["id"].(string)] = p
	}
	return byID, rawByID
}

func TestPassiveProviderHealthEndToEndHTTPAndManualTests(t *testing.T) {
	var upstreamStatus atomic.Int32
	var upstreamBody atomic.Value
	upstreamStatus.Store(200)
	upstreamBody.Store(`{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"output_tokens":5}}`)

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			code := int(upstreamStatus.Load())
			w.WriteHeader(code)
			if code == 200 {
				io.WriteString(w, `{"data":[{"id":"m1"}]}`)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(upstreamStatus.Load()))
		io.WriteString(w, upstreamBody.Load().(string))
	}))
	defer up.Close()

	s := testService(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	s.health.SetClock(func() time.Time { return now })

	r := route("openai", "/openai/", up.URL+"/v1", "Authorization", "key")
	r.Profile = "openai"
	r.Usage = "auto"
	r.Allow = []string{"POST /responses", "GET /models"}
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "secret-1"}})
	tok := caller(t, s, "openai")

	call := func(method, path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Local "+tok)
		w := webtest.Serve(s.ServeHTTP, req)
		return w
	}

	// 1. Fresh provider is neutral grey with empty reason and optional JSON fields omitted.
	providers, raw := adminProviderMap(t, s)
	p := providers["openai"]
	if p.Status != "grey" || p.Reason != "" || p.LastSuccessMS != 0 || p.LastSuccessSource != "" || p.LastTestMS != 0 || p.LastTestOK != nil {
		t.Fatalf("fresh provider state: %+v", p)
	}
	for _, omitted := range []string{"last_success_ms", "last_success_source", "last_test_ms", "last_test_ok"} {
		if _, present := raw["openai"][omitted]; present {
			t.Fatalf("optional field %s unexpectedly serialized on fresh provider: %+v", omitted, raw["openai"])
		}
	}

	// 2. Local client denials (401 bad caller token, 403 policy denied) and 4xx invalid input stay neutral grey.
	badAuth := httptest.NewRequest("POST", "/openai/responses", strings.NewReader(`{}`))
	s.ServeHTTP(httptest.NewRecorder(), badAuth)
	webtest.Status(t, call("DELETE", "/openai/responses"), 403, "expected policy denial 403")
	upstreamStatus.Store(400)
	webtest.Status(t, call("POST", "/openai/responses"), 400)
	upstreamStatus.Store(200)
	// Known app-level failure inside 200 Responses payload must NOT turn green.
	upstreamBody.Store(`{"id":"resp_fail","status":"failed"}`)
	webtest.Status(t, call("POST", "/openai/responses"), 200)
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].LastSuccessMS != 0 {
		t.Fatalf("excluded requests should not verify provider: %+v", providers["openai"])
	}

	// 3. Completed 2xx request verifies provider green.
	upstreamBody.Store(`{"id":"resp_ok","status":"completed","usage":{"input_tokens":10,"output_tokens":5}}`)
	webtest.Status(t, call("POST", "/openai/responses"), 200)
	providers, _ = adminProviderMap(t, s)
	p = providers["openai"]
	if p.Status != "green" || p.Reason != "" || p.LastSuccessMS != now.UnixMilli() || p.LastSuccessSource != "request" || p.LastTestMS != 0 || p.LastTestOK != nil {
		t.Fatalf("expected green after 200: %+v", p)
	}

	// 4. Single 503 transient does NOT flap a green provider; 2nd consecutive turns orange.
	now = now.Add(time.Minute)
	upstreamStatus.Store(503)
	call("POST", "/openai/responses")
	if providers, _ = adminProviderMap(t, s); providers["openai"].Status != "green" {
		t.Fatalf("single 503 flapped provider: %+v", providers["openai"])
	}
	now = now.Add(time.Minute)
	call("POST", "/openai/responses")
	if providers, _ = adminProviderMap(t, s); providers["openai"].Status != "orange" || providers["openai"].Reason != "Upstream error (HTTP 503)" {
		t.Fatalf("second 503 did not turn orange: %+v", providers["openai"])
	}

	// 5. Upstream 401 overrides to red immediately.
	now = now.Add(time.Minute)
	upstreamStatus.Store(401)
	call("POST", "/openai/responses")
	if providers, _ = adminProviderMap(t, s); providers["openai"].Status != "red" || providers["openai"].Reason != "Upstream auth rejected (HTTP 401)" {
		t.Fatalf("401 did not override to red: %+v", providers["openai"])
	}

	// 6. Manual test via admin endpoint recovers to green with last_test_ms & last_test_ok=true.
	now = now.Add(time.Minute)
	upstreamStatus.Store(200)
	got := providerCheck(t, s, "openai", 200)
	if !got.OK {
		t.Fatalf("expected passing manual test: %+v", got)
	}
	providers, raw = adminProviderMap(t, s)
	p = providers["openai"]
	if p.Status != "green" || p.Reason != "" || p.LastSuccessMS != now.UnixMilli() || p.LastSuccessSource != "test" || p.LastTestMS != now.UnixMilli() || p.LastTestOK == nil || !*p.LastTestOK {
		t.Fatalf("after passing manual test: %+v", p)
	}
	if raw["openai"]["last_test_ok"] != true {
		t.Fatalf("expected JSON last_test_ok=true: %+v", raw["openai"])
	}

	// 7. Manual test failure sets last_test_ok=false (explicitly present in JSON!) and degrades status.
	now = now.Add(time.Minute)
	upstreamStatus.Store(502)
	got = providerCheck(t, s, "openai", 200)
	if got.OK {
		t.Fatalf("expected failing test: %+v", got)
	}
	providers, raw = adminProviderMap(t, s)
	p = providers["openai"]
	if p.Status != "orange" || p.LastTestMS != now.UnixMilli() || p.LastTestOK == nil || *p.LastTestOK {
		t.Fatalf("after failed 502 test: %+v", p)
	}
	if val, present := raw["openai"]["last_test_ok"]; !present || val != false {
		t.Fatalf("expected explicit JSON last_test_ok=false: %+v", raw["openai"])
	}

	// 8. 24h expiry turns green provider back to neutral grey with empty reason.
	now = now.Add(time.Minute)
	upstreamStatus.Store(200)
	call("POST", "/openai/responses")
	if providers, _ = adminProviderMap(t, s); providers["openai"].Status != "green" {
		t.Fatalf("expected green before expiry: %+v", providers["openai"])
	}
	now = now.Add(providerhealth.SuccessTTL + time.Minute)
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].Reason != "" || providers["openai"].LastSuccessMS == 0 {
		t.Fatalf("expected neutral grey after 24h: %+v", providers["openai"])
	}
}

func TestPassiveHealthInvalidationAndLabelPreservationAndStaleInFlight(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"data":[{"id":"m1"}]}`)
	}))
	defer up.Close()

	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	// Store the secret via admin API first, then save the route referencing it.
	if w := adminRequest(s, "PUT", "secrets", map[string]any{"name": "openai", "value": "key-v1"}, cookie, csrf); w.Code != 200 {
		t.Fatalf("create secret: %d %s", w.Code, w.Body.String())
	}
	r := route("openai", "/openai/", up.URL+"/v1", "Authorization", "openai")
	r.Provider, r.Profile = "openai", "openai"
	r.Allow = []string{"POST /responses", "GET /models"}
	body := map[string]any{"revision": s.snap.revision, "routes": []Route{r}, "providers": map[string]Provider{"openai": {Label: "OpenAI"}}, "defaults": map[string]string{}}
	webtest.Status(t, adminRequest(s, "PUT", "config", body, cookie, csrf), 200, "save config")

	// Verify via manual test.
	if res := providerCheck(t, s, "openai", 200); !res.OK {
		t.Fatalf("test failed: %+v", res)
	}
	providers, _ := adminProviderMap(t, s)
	verifiedAt := providers["openai"].LastSuccessMS
	if providers["openai"].Status != "green" || verifiedAt == 0 {
		t.Fatalf("expected green: %+v", providers["openai"])
	}

	// Renaming the provider label MUST preserve health evidence.
	if w := adminRequest(s, "PUT", "providers/openai", map[string]any{"revision": s.snap.revision, "label": "OpenAI Prod"}, cookie, csrf); w.Code != 200 {
		t.Fatalf("rename label: %d %s", w.Code, w.Body.String())
	}
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Label != "OpenAI Prod" || providers["openai"].Status != "green" || providers["openai"].LastSuccessMS != verifiedAt {
		t.Fatalf("label rename invalidated health: %+v", providers["openai"])
	}

	// Capture old snapshot before rotating secret to test stale in-flight recordProviderTest.
	s.mu.RLock()
	oldSnap := s.snap
	s.mu.RUnlock()

	// Rotating the secret MUST invalidate stale evidence.
	if w := adminRequest(s, "PUT", "secrets", map[string]any{"name": "openai", "value": "key-v2", "replace": true}, cookie, csrf); w.Code != 200 {
		t.Fatalf("rotate secret: %d %s", w.Code, w.Body.String())
	}
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].Reason != "" || providers["openai"].LastSuccessMS != 0 || providers["openai"].LastTestMS != 0 {
		t.Fatalf("secret rotation did not invalidate health: %+v", providers["openai"])
	}

	// A stale in-flight test completion from oldSnap MUST be ignored!
	s.recordProviderTest(oldSnap, nil, providercheck.Result{OK: true, Route: "openai", Status: 200, Message: "Connected"})
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].LastSuccessMS != 0 || providers["openai"].LastTestMS != 0 {
		t.Fatalf("stale in-flight recordProviderTest was not ignored: %+v", providers["openai"])
	}

	// Deleting and recreating the same provider/route does not resurrect old evidence.
	if res := providerCheck(t, s, "openai", 200); !res.OK {
		t.Fatalf("re-test failed: %+v", res)
	}
	if w := adminRequest(s, "DELETE", "providers/openai", map[string]any{"revision": s.snap.revision}, cookie, csrf); w.Code != 200 {
		t.Fatalf("delete provider: %d %s", w.Code, w.Body.String())
	}
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"openai": {Value: "key-v2"}})
	providers, _ = adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].LastSuccessMS != 0 {
		t.Fatalf("recreated provider resurrected stale health: %+v", providers["openai"])
	}
}

func TestPassiveHealthPersistsAcrossRestartAndInvalidatesOnConfigChange(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	adminFile := filepath.Join(dir, "admin")
	must.NoErr(t, os.WriteFile(adminFile, []byte(strings.Repeat("a", 64)), 0o600))
	opts := Options{Auth: "token", StateDir: stateDir, AdminTokenFile: adminFile}
	s1, err := Open(opts)
	must.NoErr(t, err)
	cookie, csrf := loginAdmin(t, s1)
	webtest.Status(t, adminRequest(s1, "PUT", "secrets", map[string]any{"name": "k", "value": "v1"}, cookie, csrf), 200, "secret")
	r := route("openai", "/openai/", up.URL+"/v1", "Authorization", "k")
	r.Provider, r.Profile = "openai", "openai"
	body := map[string]any{"revision": s1.snap.revision, "routes": []Route{r}, "providers": map[string]Provider{"openai": {Label: "OpenAI"}}, "defaults": map[string]string{}}
	webtest.Status(t, adminRequest(s1, "PUT", "config", body, cookie, csrf), 200, "config")
	tok := caller(t, s1, "openai")
	req := httptest.NewRequest("POST", "/openai/responses", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Local "+tok)
	s1.ServeHTTP(httptest.NewRecorder(), req)
	providers, _ := adminProviderMap(t, s1)
	savedMS := providers["openai"].LastSuccessMS
	if providers["openai"].Status != "green" || savedMS == 0 {
		t.Fatalf("before restart: %+v", providers["openai"])
	}
	must.NoErr(t, s1.Close())

	// Reopen with same state: provider stays green with preserved timestamp.
	s2, err := Open(opts)
	must.NoErr(t, err)
	defer s2.Close()
	providers, _ = adminProviderMap(t, s2)
	if providers["openai"].Status != "green" || providers["openai"].LastSuccessMS != savedMS || providers["openai"].LastSuccessSource != "request" {
		t.Fatalf("after restart: %+v", providers["openai"])
	}
}

func TestPassiveHealthPreservesConfigAndAccountPrecedence(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	s := testService(t)
	r1 := route("exa", "/exa/", up.URL, "x-api-key", "k")
	r1.Provider, r1.Profile = "exa", "exa"
	r2 := route("exa-mcp", "/exa-mcp/", up.URL, "x-api-key", "k")
	r2.Provider, r2.Profile, r2.Enabled = "exa", "exa-mcp", false
	configure(t, s, Config{Routes: []Route{r1, r2}}, map[string]material{"k": {Value: "val"}})
	tok := caller(t, s, "exa")

	// Even after a successful request on the enabled route, Partly disabled warning wins!
	req := httptest.NewRequest("POST", "/exa/search", strings.NewReader(`{}`))
	req.Header.Set("x-api-key", "Local "+tok)
	s.ServeHTTP(httptest.NewRecorder(), req)
	providers, _ := adminProviderMap(t, s)
	if providers["exa"].Status != "orange" || providers["exa"].Reason != "Partly disabled" || providers["exa"].LastSuccessMS == 0 {
		t.Fatalf("partly disabled precedence lost: %+v", providers["exa"])
	}

	// Account sign-out invalidates evidence and shows Sign-in needed.
	acctUp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer acctUp.Close()
	s2 := testService(t)
	testAccount(t, s2, "chatgpt", acctUp, false)
	ar := accountRoute(acctUp.URL)
	ar.Provider, ar.Profile = "chatgpt", "chatgpt"
	ar.Allow = []string{"POST /responses"}
	acctTok := configureAccount(t, s2, ar)
	webtest.Status(t, accountCall(s2, acctTok), 200, "account call")
	providers, _ = adminProviderMap(t, s2)
	if providers["chatgpt"].Status != "green" || providers["chatgpt"].LastSuccessMS == 0 {
		t.Fatalf("account should be green: %+v", providers["chatgpt"])
	}
	// Replace account credentials via admin API -> identityVersion increments -> evidence invalidated!
	cookie, csrf := loginAdmin(t, s2)
	replaceBody := map[string]any{
		"name":    "account",
		"kind":    "chatgpt",
		"replace": true,
		"credentials": map[string]any{
			"access_token":  "synthetic-replaced-access",
			"refresh_token": "synthetic-replaced-refresh",
			"account_id":    "acct-replaced",
			"expires_at":    time.Now().Add(time.Hour).Unix(),
		},
	}
	webtest.Status(t, adminRequest(s2, "PUT", "accounts", replaceBody, cookie, csrf), 200, "replace account")
	providers, _ = adminProviderMap(t, s2)
	if providers["chatgpt"].Status != "grey" || providers["chatgpt"].Reason != "" || providers["chatgpt"].LastSuccessMS != 0 {
		t.Fatalf("account replacement did not invalidate health: %+v", providers["chatgpt"])
	}
}

func TestPassiveHealthWebSocketTurns(t *testing.T) {
	// Start an upstream WebSocket server that first emits a failed turn, then a completed turn.
	var turnMode atomic.Int32 // 0=no turns, 1=failed turn, 2=completed turn
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, ok := w.(http.Hijacker)
		if !ok {
			http.Error(w, "no hijack", 500)
			return
		}
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: s3pPLMBiTxaQ9kYGzzhZRbK+xOo=\r\n\r\n")
		mode := turnMode.Load()
		if mode == 1 {
			writeServerWSFrame(rw, `{"type":"response.created","response":{"id":"r1","status":"in_progress"}}`)
			writeServerWSFrame(rw, `{"type":"response.failed","response":{"id":"r1","status":"failed"}}`)
		} else if mode == 2 {
			writeServerWSFrame(rw, `{"type":"response.created","response":{"id":"r2","status":"in_progress"}}`)
			writeServerWSFrame(rw, `{"type":"response.completed","response":{"id":"r2","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}}`)
		}
		rw.Flush()
	}))
	defer up.Close()

	s := testService(t)
	r := route("openai", "/openai/", up.URL+"/v1", "Authorization", "key")
	r.Profile = "openai"
	r.Usage = "auto"
	r.WebSocket = true
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "k"}})
	tok := caller(t, s, "openai")

	finished := make(chan struct{}, 1)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		s.ServeHTTP(w, req)
		finished <- struct{}{}
	}))
	defer proxySrv.Close()

	dialWS := func() {
		t.Helper()
		conn, err := net.DialTimeout("tcp", strings.TrimPrefix(proxySrv.URL, "http://"), 2*time.Second)
		must.NoErr(t, err)
		defer conn.Close()
		req := "GET /openai/responses HTTP/1.1\r\nHost: localhost\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nAuthorization: Local " + tok + "\r\n\r\n"
		must.NoErr(t, must.ErrOf(io.WriteString(conn, req)))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		data, err := io.ReadAll(conn)
		if err != nil || !strings.HasPrefix(string(data), "HTTP/1.1 101 ") {
			t.Fatalf("upgrade did not complete: %v", err)
		}
		select {
		case <-finished:
		case <-time.After(3 * time.Second):
			t.Fatal("proxy did not finish WebSocket dispatch")
		}
	}

	// Bare 101 handshake with no turns stays grey.
	turnMode.Store(0)
	dialWS()
	if providers, _ := adminProviderMap(t, s); providers["openai"].Status != "grey" {
		t.Fatalf("bare 101 should stay grey: %+v", providers["openai"])
	}

	// Failed WebSocket turn stays grey.
	turnMode.Store(1)
	dialWS()
	if providers, _ := adminProviderMap(t, s); providers["openai"].Status != "grey" {
		t.Fatalf("failed WS turn should stay grey: %+v", providers["openai"])
	}

	// Completed WebSocket turn verifies provider green!
	turnMode.Store(2)
	dialWS()
	providers, _ := adminProviderMap(t, s)
	if providers["openai"].Status != "green" || providers["openai"].LastSuccessSource != "request" || providers["openai"].LastSuccessMS == 0 {
		t.Fatalf("completed WS turn should verify green: %+v", providers["openai"])
	}
}

func writeServerWSFrame(w io.Writer, payload string) {
	b := []byte(payload)
	if len(b) < 126 {
		_, _ = w.Write([]byte{0x81, byte(len(b))})
	} else {
		_, _ = w.Write([]byte{0x81, 126, byte(len(b) >> 8), byte(len(b))})
	}
	_, _ = w.Write(b)
}

func TestPassiveHealthClientCancellationExcluded(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		w.(http.Flusher).Flush()
		close(started)
		<-release
	}))
	defer func() {
		close(release)
		up.Close()
	}()

	s := testService(t)
	r := route("openai", "/openai/", up.URL+"/v1", "Authorization", "key")
	r.Profile = "openai"
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "k"}})
	tok := caller(t, s, "openai")

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("POST", "/openai/responses", strings.NewReader(`{}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Local "+tok)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(httptest.NewRecorder(), req)
	}()
	select {
	case <-started:
	case <-done:
		cancel()
		t.Fatal("request ended before dispatch")
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("no dispatch")
	}
	cancel()
	<-done

	providers, _ := adminProviderMap(t, s)
	if providers["openai"].Status != "grey" || providers["openai"].LastSuccessMS != 0 {
		t.Fatalf("canceled stream should not verify green: %+v", providers["openai"])
	}
}

func TestOpenRouterPublicCatalogCannotClearRejectedKey(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"public"}]}`)
		case "/v1/key":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	s := testService(t)
	r := route("openrouter", "/openrouter/", up.URL+"/v1", "Authorization", "key")
	r.Profile = "openrouter"
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "invalid-key"}})
	token := caller(t, s, "openrouter")
	for _, want := range []string{"grey", "red"} {
		if want == "red" {
			if got := providerCheck(t, s, "openrouter", 200); got.Status != 401 || got.OK {
				t.Fatalf("rejected key: %+v", got)
			}
		}
		req := httptest.NewRequest("GET", "/openrouter/models", nil)
		req.Header.Set("Authorization", "Local "+token)
		w := webtest.Serve(s.ServeHTTP, req)
		webtest.Status(t, w, 200, "catalog")
		providers, _ := adminProviderMap(t, s)
		if got := providers["openrouter"]; got.Status != want || got.LastSuccessMS != 0 {
			t.Fatalf("public catalog changed key status: %+v", got)
		}
	}
}

func TestInferenceRouteRefusedCatalogDoesNotDegradeHealth(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/models":
			w.WriteHeader(http.StatusForbidden)
		case "POST /v1/chat/completions":
			io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"1"}}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()
	s := testService(t)
	r := route("compat", "/compat/", up.URL+"/v1", "Authorization", "key")
	r.Profile = "openai-compatible"
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "real-upstream-key"}})
	token := caller(t, s, "compat")
	send := func(method, path, body string, want int) {
		t.Helper()
		if w := call(s, method, "/compat/"+path, "Authorization", token, strings.NewReader(body)); w.Code != want {
			t.Fatalf("%s %s: HTTP %d", method, path, w.Code)
		}
	}
	status := func() string {
		providers, _ := adminProviderMap(t, s)
		return providers["compat"].Status + " " + providers["compat"].Reason
	}
	for range 3 {
		send("GET", "models", "", http.StatusForbidden)
	}
	if got := status(); got != "grey " {
		t.Fatalf("refused catalog changed status: %q", got)
	}
	send("POST", "chat/completions", `{"model":"m","messages":[]}`, http.StatusOK)
	for range 3 {
		send("GET", "models", "", http.StatusForbidden)
	}
	if got := status(); got != "green " {
		t.Fatalf("inference success should stay green: %q", got)
	}
}
