package mcpbridge

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func testBinding(server, caller string) Binding {
	return Binding{
		Server:       server,
		Caller:       caller,
		Registration: "reg-" + server,
		Approval:     "app-" + server + "-" + caller,
		Epoch:        "epoch-1",
	}
}

type recordedCall struct {
	mu     sync.Mutex
	calls  int
	status int
	bytes  int64
}

func (r *recordedCall) record(status int, n int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls++
	r.status = status
	r.bytes = n
}

func (r *recordedCall) snapshot() (int, int, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, r.status, r.bytes
}

func testHooks(resource, token string, b Binding, rec *recordedCall) Hooks {
	return Hooks{
		Acquire: func(context.Context) (Target, error) {
			return Target{
				Binding:     b,
				Resource:    resource,
				AccessToken: token,
				Revision:    7,
			}, nil
		},
		Valid: func(got Binding) bool { return got == b },
		Record: func(status int, n int64) {
			if rec != nil {
				rec.record(status, n)
			}
		},
	}
}

func assertIsolationHeaders(t *testing.T, h http.Header) {
	t.Helper()
	if got := h.Get("Content-Security-Policy"); got != "sandbox" {
		t.Errorf("Content-Security-Policy = %q, want sandbox", got)
	}
	if got := h.Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", got)
	}
	if got := h.Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
}

func TestForwardMethodCheckAndAllowHeader(t *testing.T) {
	var upstreamHits atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
	b := testBinding("srv1", "caller1")

	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			var acquireHits atomic.Int32
			rec := &recordedCall{}
			h := Hooks{
				Acquire: func(context.Context) (Target, error) {
					acquireHits.Add(1)
					return Target{Binding: b, Resource: up.URL + "/mcp", AccessToken: "tok"}, nil
				},
				Valid:  func(Binding) bool { return true },
				Record: rec.record,
			}
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(method, "/mcp/srv1/", nil)
			f.Serve(rr, req, b, h)

			webtest.Status(t, rr, http.StatusMethodNotAllowed)
			if got := rr.Header().Get("Allow"); got != "POST, DELETE" {
				t.Fatalf("Allow = %q, want %q", got, "POST, DELETE")
			}
			assertIsolationHeaders(t, rr.Header())
			if acquireHits.Load() != 0 || upstreamHits.Load() != 0 {
				t.Fatalf("method %s triggered acquire=%d upstream=%d", method, acquireHits.Load(), upstreamHits.Load())
			}
			calls, status, _ := rec.snapshot()
			if calls != 1 || status != http.StatusMethodNotAllowed {
				t.Fatalf("record = (calls=%d, status=%d), want (1, 405)", calls, status)
			}
		})
	}
}

func TestForwardExactResourcePathAndDynamicTransportSwap(t *testing.T) {
	var gotPath, gotQuery, gotAuth string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotQuery = r.URL.RawQuery
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{}}`)
	}))
	defer up.Close()

	// Supply a client with a CookieJar and no Transport yet, then swap Transport
	// after NewForwarder and before first use (mirrors test transport setup).
	jar, err := cookiejar.New(nil)
	must.NoErr(t, err)
	client := &http.Client{Jar: jar}
	f := NewForwarder(client, 1<<20, 5*time.Second, 8)
	client.Transport = up.Client().Transport

	b := testBinding("srv1", "caller1")
	for _, wantPath := range []string{"/v1/mcp", "/v1/mcp/", "/v1/a%2Fb/mcp"} {
		rec := &recordedCall{}
		rr := httptest.NewRecorder()
		req := webtest.JSON(http.MethodPost, "/mcp/srv1/?should_not=copy", `{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Authorization", "Bearer caller-secret")

		f.Serve(rr, req, b, testHooks(up.URL+wantPath, "up-tok-123", b, rec))
		if rr.Code != http.StatusOK {
			t.Fatalf("path %q: status = %d body=%s", wantPath, rr.Code, rr.Body.String())
		}
		if gotPath != wantPath {
			t.Fatalf("upstream path = %q, want %q", gotPath, wantPath)
		}
		if gotQuery != "" {
			t.Fatalf("upstream query = %q, want empty", gotQuery)
		}
		if gotAuth != "Bearer up-tok-123" {
			t.Fatalf("upstream auth = %q, want Bearer up-tok-123", gotAuth)
		}
		calls, status, n := rec.snapshot()
		if calls != 1 || status != 200 || n != int64(rr.Body.Len()) {
			t.Fatalf("record = (%d, %d, %d)", calls, status, n)
		}
	}

	// Non-HTTPS, userinfo, or fragment resources fail closed with 503.
	for _, badResource := range []string{
		"http://127.0.0.1:8080/mcp",
		"https://user:pass@127.0.0.1/mcp",
		"https://127.0.0.1/mcp#frag",
		"://bad",
	} {
		rec := &recordedCall{}
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(badResource, "up-tok", b, rec))
		if rr.Code != http.StatusServiceUnavailable {
			t.Fatalf("bad resource %q: status = %d, want 503", badResource, rr.Code)
		}
		calls, status, _ := rec.snapshot()
		if calls != 1 || status != http.StatusServiceUnavailable {
			t.Fatalf("bad resource %q record = (%d, %d)", badResource, calls, status)
		}
	}
}

func TestForwardOutboundHeaderAllowlistAndLimits(t *testing.T) {
	var seenHeaders http.Header
	var seenTrailers http.Header
	var upstreamHits atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		_, _ = io.ReadAll(r.Body)
		seenHeaders = r.Header.Clone()
		seenTrailers = r.Trailer.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
	b := testBinding("srv1", "caller1")

	t.Run("preserves allowlist and strips forbidden headers and trailers", func(t *testing.T) {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Content-Type", "application/json; charset=utf-8")
		req.Header.Set("Mcp-Protocol-Version", "2025-11-25")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", "read_file")
		req.Header["mcp-param-path"] = []string{"/tmp/demo"} // non-canonical key
		req.Header.Set("Mcp-Param-Limit", "10")
		// Headers that must be stripped:
		req.Header.Set("Authorization", "Bearer bridge-caller-token")
		req.Header.Set("Cookie", "session=evil")
		req.Header.Set("Last-Event-ID", "evt-99")
		req.Header.Set("Origin", "https://evil.example")
		req.Header.Set("X-Forwarded-For", "1.2.3.4")
		req.Header.Set("X-Real-IP", "1.2.3.4")
		req.Header.Set("Forwarded", "for=1.2.3.4")
		req.Header.Set("Proxy-Authorization", "Basic secret")
		req.Header.Set("X-Term-LLM-Proxy-Admin", "1")
		req.Header.Set("X-Custom-Leak", "secret")
		req.Trailer = http.Header{"X-Smuggled-Trailer": []string{"bad"}}

		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "upstream-access", b, nil))
		webtest.Status(t, rr, http.StatusOK)
		if seenHeaders.Get("Authorization") != "Bearer upstream-access" {
			t.Fatalf("Authorization = %q", seenHeaders.Get("Authorization"))
		}
		if seenHeaders.Get("Accept") != "application/json, text/event-stream" ||
			seenHeaders.Get("Content-Type") != "application/json; charset=utf-8" ||
			seenHeaders.Get("Mcp-Protocol-Version") != "2025-11-25" ||
			seenHeaders.Get("Mcp-Method") != "tools/call" ||
			seenHeaders.Get("Mcp-Name") != "read_file" ||
			seenHeaders.Get("Mcp-Param-Path") != "/tmp/demo" ||
			seenHeaders.Get("Mcp-Param-Limit") != "10" {
			t.Fatalf("missing allowlisted headers: %v", seenHeaders)
		}
		for _, stripped := range []string{
			"Cookie", "Last-Event-ID", "Origin", "X-Forwarded-For", "X-Real-IP",
			"Forwarded", "Proxy-Authorization", "X-Term-LLM-Proxy-Admin", "X-Custom-Leak",
		} {
			if got := seenHeaders.Get(stripped); got != "" {
				t.Errorf("header %s leaked upstream: %q", stripped, got)
			}
		}
		if len(seenTrailers) != 0 {
			t.Errorf("request trailers leaked upstream: %v", seenTrailers)
		}
	})

	t.Run("mcp-param count cap at 32", func(t *testing.T) {
		before := upstreamHits.Load()
		req32 := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		for i := 0; i < 32; i++ {
			req32.Header.Set(fmt.Sprintf("Mcp-Param-K%d", i), "v")
		}
		rr32 := httptest.NewRecorder()
		f.Serve(rr32, req32, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr32, http.StatusOK, "32 params")

		req33 := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		for i := 0; i < 33; i++ {
			req33.Header.Set(fmt.Sprintf("Mcp-Param-K%d", i), "v")
		}
		rr33 := httptest.NewRecorder()
		f.Serve(rr33, req33, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr33, http.StatusRequestHeaderFieldsTooLarge, "33 params")
		if upstreamHits.Load() != before+1 {
			t.Fatalf("33 params dispatched upstream")
		}
	})

	t.Run("mcp-param total bytes cap at 8 KiB", func(t *testing.T) {
		before := upstreamHits.Load()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Param-A", strings.Repeat("a", 4096))
		req.Header.Set("Mcp-Param-B", strings.Repeat("b", 4096))
		rr := httptest.NewRecorder()
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusRequestHeaderFieldsTooLarge, "oversize params")
		if upstreamHits.Load() != before {
			t.Fatalf("oversize params dispatched upstream")
		}
	})

	t.Run("rejects duplicate single headers and empty param suffix", func(t *testing.T) {
		before := upstreamHits.Load()
		for _, tc := range []struct {
			name string
			hdr  http.Header
		}{
			{"dup session", http.Header{"Mcp-Session-Id": {"a", "b"}}},
			{"dup session mixed case", http.Header{"Mcp-Session-Id": {"a"}, "mcp-session-id": {"b"}}},
			{"dup content-type", http.Header{"Content-Type": {"application/json", "text/plain"}}},
			{"dup protocol", http.Header{"Mcp-Protocol-Version": {"2025-11-25", "2026-07-28"}}},
			{"empty param suffix", http.Header{"Mcp-Param-": {"x"}}},
		} {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
			req.Header = tc.hdr
			f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
			if rr.Code != http.StatusBadRequest {
				t.Errorf("%s: status = %d, want 400", tc.name, rr.Code)
			}
		}
		if upstreamHits.Load() != before {
			t.Fatalf("invalid headers dispatched upstream")
		}
	})
}

func TestForwardBodyLimitChunkedAndContentLength(t *testing.T) {
	var upstreamHits, acquireHits atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 64, 5*time.Second, 8)
	b := testBinding("srv1", "caller1")
	h := Hooks{
		Acquire: func(context.Context) (Target, error) {
			acquireHits.Add(1)
			return Target{Binding: b, Resource: up.URL + "/mcp", AccessToken: "tok"}, nil
		},
		Valid: func(Binding) bool { return true },
	}

	// Exact 64 bytes succeeds.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(strings.Repeat("x", 64)))
	f.Serve(rr, req, b, h)
	if rr.Code != http.StatusOK || upstreamHits.Load() != 1 {
		t.Fatalf("64-byte body: code=%d hits=%d", rr.Code, upstreamHits.Load())
	}

	// Known Content-Length > 64 fails with 413 without Acquire or upstream.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(strings.Repeat("x", 65)))
	f.Serve(rr, req, b, h)
	webtest.Status(t, rr, http.StatusRequestEntityTooLarge, "65-byte Content-Length")
	if acquireHits.Load() != 1 || upstreamHits.Load() != 1 {
		t.Fatalf("oversize Content-Length called acquire=%d upstream=%d", acquireHits.Load(), upstreamHits.Load())
	}

	// Chunked body (ContentLength = -1) > 64 fails with 413 without Acquire or upstream.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", io.NopCloser(strings.NewReader(strings.Repeat("x", 65))))
	req.ContentLength = -1
	f.Serve(rr, req, b, h)
	webtest.Status(t, rr, http.StatusRequestEntityTooLarge, "65-byte chunked")
	if acquireHits.Load() != 1 || upstreamHits.Load() != 1 {
		t.Fatalf("oversize chunked called acquire=%d upstream=%d", acquireHits.Load(), upstreamHits.Load())
	}

	// Verify maxBody clamps to 8 MiB when larger value passed.
	fClamped := NewForwarder(up.Client(), 64<<20, 5*time.Second, 8)
	if fClamped.maxBody != forwardMaxBodyBytes {
		t.Fatalf("clamped maxBody = %d, want %d", fClamped.maxBody, forwardMaxBodyBytes)
	}
}

func TestForwardResponseSanitizationAndStatusMapping(t *testing.T) {
	b := testBinding("srv1", "caller1")
	const secretToken = "upstream-secret-tok-xyz"

	t.Run("202 Accepted empty body", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Mcp-Protocol-Version", "2025-11-25")
			w.Header().Set("Set-Cookie", "bad=1")
			w.WriteHeader(http.StatusAccepted)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		rec := &recordedCall{}
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, rec))
		if rr.Code != http.StatusAccepted || rr.Body.Len() != 0 {
			t.Fatalf("202: code=%d body=%q", rr.Code, rr.Body.String())
		}
		if rr.Header().Get("Set-Cookie") != "" {
			t.Fatalf("Set-Cookie leaked")
		}
		if rr.Header().Get("Mcp-Protocol-Version") != "2025-11-25" {
			t.Fatalf("Mcp-Protocol-Version = %q", rr.Header().Get("Mcp-Protocol-Version"))
		}
		assertIsolationHeaders(t, rr.Header())
		calls, status, n := rec.snapshot()
		if calls != 1 || status != 202 || n != 0 {
			t.Fatalf("record = (%d, %d, %d)", calls, status, n)
		}
	})

	t.Run("upstream 401 calls Rejected and returns 503 without replay or challenge", func(t *testing.T) {
		var upstreamHits atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			w.Header().Set("WWW-Authenticate", `Bearer realm="upstream", resource_metadata="https://evil.example/.well-known"`)
			w.Header().Set("Set-Cookie", "a=b")
			http.Error(w, "raw upstream unauthorized "+secretToken, http.StatusUnauthorized)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		var rejected atomic.Value
		rec := &recordedCall{}
		h := testHooks(up.URL+"/mcp", secretToken, b, rec)
		h.Rejected = func(tgt Target) { rejected.Store(tgt) }

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
		f.Serve(rr, req, b, h)

		webtest.Status(t, rr, http.StatusServiceUnavailable)
		if upstreamHits.Load() != 1 {
			t.Fatalf("upstreamHits = %d, want 1 (no replay)", upstreamHits.Load())
		}
		if rr.Header().Get("WWW-Authenticate") != "" || rr.Header().Get("Set-Cookie") != "" {
			t.Fatalf("leaked auth/cookie header: %v", rr.Header())
		}
		if strings.Contains(rr.Body.String(), secretToken) {
			t.Fatalf("body leaked token: %s", rr.Body.String())
		}
		gotRejected, ok := rejected.Load().(Target)
		if !ok || gotRejected.Revision != 7 || gotRejected.AccessToken != secretToken || gotRejected.Binding != b {
			t.Fatalf("Rejected target = %+v", gotRejected)
		}
		assertIsolationHeaders(t, rr.Header())
	})

	t.Run("upstream 403 insufficient_scope returns 403 without step-up challenge", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="mcp", error="insufficient_scope", scope="files:write"`)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `<html>secret</html>`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))

		webtest.Status(t, rr, http.StatusForbidden)
		if rr.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("WWW-Authenticate leaked: %q", rr.Header().Get("WWW-Authenticate"))
		}
		if !strings.Contains(rr.Body.String(), "upstream_insufficient_scope") {
			t.Fatalf("body = %q, want upstream_insufficient_scope", rr.Body.String())
		}
		if strings.Contains(rr.Body.String(), "<html>") {
			t.Fatalf("HTML leaked: %q", rr.Body.String())
		}
		assertIsolationHeaders(t, rr.Header())
	})

	t.Run("403 realm named insufficient_scope is not misclassified", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="insufficient_scope", error_description="insufficient_scope"`)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"error":"ordinary_forbidden"}`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))

		webtest.Status(t, rr, http.StatusForbidden)
		if rr.Header().Get("WWW-Authenticate") != "" {
			t.Fatalf("WWW-Authenticate leaked")
		}
		if strings.Contains(rr.Body.String(), "upstream_insufficient_scope") || !strings.Contains(rr.Body.String(), "ordinary_forbidden") {
			t.Fatalf("unexpected body: %s", rr.Body.String())
		}
	})

	t.Run("upstream redirect refused with 502 and never followed", func(t *testing.T) {
		var redirectTargetHits atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/redirected" {
				redirectTargetHits.Add(1)
				return
			}
			w.Header().Set("Location", "/redirected")
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))

		webtest.Status(t, rr, http.StatusBadGateway)
		if redirectTargetHits.Load() != 0 {
			t.Fatalf("redirect target was followed")
		}
		if rr.Header().Get("Location") != "" {
			t.Fatalf("Location header leaked")
		}
	})

	t.Run("unsafe 200 HTML rejected with 502 and 429 preserves Retry-After without HTML", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Mcp-Name") == "html200" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, "<script>alert(1)</script>")
				return
			}
			w.Header().Set("Content-Type", "text/html")
			w.Header().Set("Retry-After", "42")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, "<html>rate limited</html>")
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)

		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Name", "html200")
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))
		if rr.Code != http.StatusBadGateway || strings.Contains(rr.Body.String(), "<script>") {
			t.Fatalf("html200: code=%d body=%s", rr.Code, rr.Body.String())
		}

		rr = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))
		if rr.Code != http.StatusTooManyRequests || rr.Header().Get("Retry-After") != "42" || strings.Contains(rr.Body.String(), "<html>") {
			t.Fatalf("429: code=%d retry=%q body=%s", rr.Code, rr.Header().Get("Retry-After"), rr.Body.String())
		}
	})

	t.Run("suppresses response trailers, cookies, and reflected tokens in headers", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8; echo="+secretToken)
			w.Header().Set("Mcp-Protocol-Version", "ver-"+secretToken)
			w.Header().Set("Set-Cookie", "sid=123")
			w.Header().Set("X-Debug-Leak", "nope")
			w.Header().Set("Trailer", "X-Late-Trailer")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"ok":true}`)
			w.Header().Set("X-Late-Trailer", "smuggled")
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", secretToken, b, nil))

		webtest.Status(t, rr, http.StatusOK)
		if ct := rr.Header().Get("Content-Type"); ct != "application/json; charset=utf-8" {
			t.Fatalf("Content-Type = %q", ct)
		}
		if rr.Header().Get("Mcp-Protocol-Version") != "" {
			t.Fatalf("reflected token in Mcp-Protocol-Version was not dropped: %q", rr.Header().Get("Mcp-Protocol-Version"))
		}
		if rr.Header().Get("Set-Cookie") != "" || rr.Header().Get("X-Debug-Leak") != "" || rr.Header().Get("Trailer") != "" || rr.Header().Get("X-Late-Trailer") != "" {
			t.Fatalf("unexpected response headers: %v", rr.Header())
		}
	})
}

func TestForwardUnbufferedSSEAndMidStreamCancellation(t *testing.T) {
	chunk1Sent := make(chan struct{})
	upstreamCanceled := make(chan struct{})
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		rc := http.NewResponseController(w)
		_, _ = io.WriteString(w, "data: {\"event\":1}\n\n")
		_ = rc.Flush()
		close(chunk1Sent)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 10*time.Second, 8)
	b := testBinding("srv1", "caller1")
	rec := &recordedCall{}
	done := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		f.Serve(w, r, b, testHooks(up.URL+"/mcp", "tok", b, rec))
	}))
	defer srv.Close()

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call"}`))
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := srv.Client().Do(req)
	must.NoErr(t, err)
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	assertIsolationHeaders(t, resp.Header)

	// Chunk 1 must arrive immediately without waiting for upstream EOF.
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadString('\n')
	if err != nil || !strings.Contains(line, `"event":1`) {
		t.Fatalf("first SSE line = %q err=%v", line, err)
	}
	<-chunk1Sent

	// Cancel mid-stream: must close stream without rewriting status and release slot.
	f.Cancel("srv1", "caller1")

	select {
	case <-upstreamCanceled:
	case <-time.After(3 * time.Second):
		t.Fatal("upstream SSE was not canceled")
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Serve did not finish after mid-stream Cancel")
	}
	// Client reader must see stream end cleanly.
	_, _ = io.ReadAll(br)

	calls, status, n := rec.snapshot()
	if calls != 1 || status != http.StatusOK || n < int64(len(`data: {"event":1}`+"\n\n")) {
		t.Fatalf("SSE record = (calls=%d, status=%d, bytes=%d)", calls, status, n)
	}
}

func TestForwardCancelDuringRefreshHeadersAndWildcardScoping(t *testing.T) {
	t.Run("cancel during h.Acquire aborts refresh without upstream call", func(t *testing.T) {
		var upstreamHits atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")
		inAcquire := make(chan struct{})
		rec := &recordedCall{}
		h := Hooks{
			Acquire: func(ctx context.Context) (Target, error) {
				close(inAcquire)
				<-ctx.Done()
				return Target{}, ctx.Err()
			},
			Valid:  func(Binding) bool { return true },
			Record: rec.record,
		}

		rr := httptest.NewRecorder()
		done := make(chan struct{})
		go func() {
			defer close(done)
			f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, h)
		}()

		<-inAcquire
		f.Cancel("srv1", "")
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Serve stuck in Acquire after Cancel")
		}
		if rr.Code != http.StatusServiceUnavailable || upstreamHits.Load() != 0 {
			t.Fatalf("code=%d hits=%d", rr.Code, upstreamHits.Load())
		}
		calls, status, _ := rec.snapshot()
		if calls != 1 || status != http.StatusServiceUnavailable {
			t.Fatalf("record = (%d, %d)", calls, status)
		}
	})

	t.Run("cancel while waiting for headers respects wildcard scoping", func(t *testing.T) {
		entered := make(chan string, 3)
		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseAll := func() { releaseOnce.Do(func() { close(release) }) }
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			entered <- r.Header.Get("Mcp-Name")
			select {
			case <-r.Context().Done():
				return
			case <-release:
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer up.Close()
		defer releaseAll()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b11 := testBinding("srv1", "caller1")
		b12 := testBinding("srv1", "caller2")
		b21 := testBinding("srv2", "caller1")

		run := func(name string, b Binding) (*httptest.ResponseRecorder, chan struct{}) {
			rr := httptest.NewRecorder()
			done := make(chan struct{})
			req := httptest.NewRequest(http.MethodPost, "/mcp/"+b.Server+"/", strings.NewReader(`{}`))
			req.Header.Set("Mcp-Name", name)
			go func() {
				defer close(done)
				f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
			}()
			return rr, done
		}

		rr11, done11 := run("11", b11)
		rr12, done12 := run("12", b12)
		rr21, done21 := run("21", b21)

		for i := 0; i < 3; i++ {
			<-entered
		}

		// Cancel only (srv1, caller1).
		f.Cancel("srv1", "caller1")
		select {
		case <-done11:
		case <-time.After(3 * time.Second):
			t.Fatal("targeted request not canceled")
		}
		webtest.Status(t, rr11, http.StatusServiceUnavailable, "canceled request")

		// Other two must still be alive until released.
		select {
		case <-done12:
			t.Fatal("srv1/caller2 was unexpectedly canceled")
		case <-done21:
			t.Fatal("srv2/caller1 was unexpectedly canceled")
		default:
		}

		// Cancel wildcard caller1 across all servers -> cancels srv2/caller1 only.
		f.Cancel("", "caller1")
		select {
		case <-done21:
		case <-time.After(3 * time.Second):
			t.Fatal("wildcard caller cancel did not cancel srv2/caller1")
		}
		webtest.Status(t, rr21, http.StatusServiceUnavailable, "wildcard canceled request")
		select {
		case <-done12:
			t.Fatal("srv1/caller2 was unexpectedly canceled by caller1 wildcard")
		default:
		}

		// Release remaining request.
		releaseAll()
		select {
		case <-done12:
		case <-time.After(3 * time.Second):
			t.Fatal("surviving request did not complete")
		}
		webtest.Status(t, rr12, http.StatusOK, "surviving request")
	})
}

func TestForwardHooksValidationNoDeadlockAndNoReplay(t *testing.T) {
	t.Run("h.Valid becomes false after h.Acquire blocks dispatch", func(t *testing.T) {
		var upstreamHits atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")
		var valid atomic.Bool
		valid.Store(true)
		rec := &recordedCall{}
		h := Hooks{
			Acquire: func(context.Context) (Target, error) {
				valid.Store(false)
				return Target{Binding: b, Resource: up.URL + "/mcp", AccessToken: "tok"}, nil
			},
			Valid:  func(Binding) bool { return valid.Load() },
			Record: rec.record,
		}
		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, h)
		if rr.Code != http.StatusForbidden || upstreamHits.Load() != 0 {
			t.Fatalf("code=%d hits=%d, want 403 and 0 hits", rr.Code, upstreamHits.Load())
		}
		calls, status, _ := rec.snapshot()
		if calls != 1 || status != http.StatusForbidden {
			t.Fatalf("record = (%d, %d)", calls, status)
		}
	})

	t.Run("h.Acquire error or binding mismatch returns 503", func(t *testing.T) {
		var upstreamHits atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")

		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, Hooks{
			Acquire: func(context.Context) (Target, error) { return Target{}, errors.New("refresh failed") },
			Valid:   func(Binding) bool { return true },
		})
		webtest.Status(t, rr, http.StatusServiceUnavailable, "acquire error")

		rr = httptest.NewRecorder()
		wrongBinding := b
		wrongBinding.Epoch = "epoch-2"
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, Hooks{
			Acquire: func(context.Context) (Target, error) {
				return Target{Binding: wrongBinding, Resource: up.URL + "/mcp", AccessToken: "tok"}, nil
			},
			Valid: func(Binding) bool { return true },
		})
		if rr.Code != http.StatusServiceUnavailable || upstreamHits.Load() != 0 {
			t.Fatalf("binding mismatch code=%d hits=%d", rr.Code, upstreamHits.Load())
		}
	})

	t.Run("no hooks invoked while holding forwarder mutex (Cancel inside every hook)", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")
		var hookCalls atomic.Int32
		h := Hooks{
			Valid: func(Binding) bool {
				hookCalls.Add(1)
				f.Cancel("other-srv", "")
				return true
			},
			Acquire: func(context.Context) (Target, error) {
				hookCalls.Add(1)
				f.Cancel("other-srv", "")
				return Target{Binding: b, Resource: up.URL + "/mcp", AccessToken: "tok"}, nil
			},
			Rejected: func(Target) {
				hookCalls.Add(1)
				f.Cancel("other-srv", "")
			},
			Record: func(int, int64) {
				hookCalls.Add(1)
				f.Cancel("other-srv", "")
			},
		}

		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, h)
		if rr.Code != http.StatusServiceUnavailable || hookCalls.Load() < 4 {
			t.Fatalf("code=%d hookCalls=%d", rr.Code, hookCalls.Load())
		}
	})

	t.Run("transport error returns 502 without replay", func(t *testing.T) {
		var attempts atomic.Int32
		client := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				attempts.Add(1)
				if req.GetBody != nil {
					t.Error("GetBody must be nil to prevent replay")
				}
				if req.Body == nil || req.Body == http.NoBody {
					t.Error("Body must be non-replayable sentinel even when empty")
				}
				return nil, io.ErrUnexpectedEOF
			}),
		}
		f := NewForwarder(client, 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")
		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", nil), b, testHooks("https://mcp.example/v1", "tok", b, nil))
		if rr.Code != http.StatusBadGateway || attempts.Load() != 1 {
			t.Fatalf("code=%d attempts=%d, want 502 and 1", rr.Code, attempts.Load())
		}
	})
}

func TestForwardConcurrencySaturationFailFast(t *testing.T) {
	entered := make(chan struct{}, 16)
	release := make(chan struct{})
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered <- struct{}{}
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	// maxConcurrent=16 -> per-(server,caller) limit is 4.
	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 16)
	b1 := testBinding("srv1", "caller1")
	b2 := testBinding("srv1", "caller2")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := httptest.NewRecorder()
			f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b1, testHooks(up.URL+"/mcp", "tok", b1, nil))
			if rr.Code != http.StatusOK {
				t.Errorf("admitted caller1 req got %d", rr.Code)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		<-entered
	}

	// 5th concurrent request from caller1 fails fast with 503.
	rrOver := httptest.NewRecorder()
	f.Serve(rrOver, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b1, testHooks(up.URL+"/mcp", "tok", b1, nil))
	webtest.Status(t, rrOver, http.StatusServiceUnavailable, "per-caller saturation")

	// Another caller (caller2) is still admitted while caller1 is saturated.
	wg.Add(1)
	go func() {
		defer wg.Done()
		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b2, testHooks(up.URL+"/mcp", "tok", b2, nil))
		if rr.Code != http.StatusOK {
			t.Errorf("caller2 got %d, want 200", rr.Code)
		}
	}()
	<-entered

	close(release)
	wg.Wait()

	// Global cap test with maxConcurrent=2.
	release2 := make(chan struct{})
	entered2 := make(chan struct{}, 4)
	up2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entered2 <- struct{}{}
		<-release2
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up2.Close()

	f2 := NewForwarder(up2.Client(), 1<<20, 5*time.Second, 2)
	for _, b := range []Binding{b1, b2} {
		wg.Add(1)
		go func(b Binding) {
			defer wg.Done()
			rr := httptest.NewRecorder()
			f2.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up2.URL+"/mcp", "tok", b, nil))
		}(b)
	}
	<-entered2
	<-entered2

	b3 := testBinding("srv2", "caller3")
	rrGlobal := httptest.NewRecorder()
	f2.Serve(rrGlobal, httptest.NewRequest(http.MethodPost, "/mcp/srv2/", strings.NewReader(`{}`)), b3, testHooks(up2.URL+"/mcp", "tok", b3, nil))
	webtest.Status(t, rrGlobal, http.StatusServiceUnavailable, "global saturation")
	close(release2)
	wg.Wait()
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestForwardRequestBodyBufferCleared(t *testing.T) {
	payload := []byte("sensitive-tool-argument-xyz")
	b := newForwardNonReplayBody(payload)
	got, err := io.ReadAll(b)
	if err != nil || !bytes.Equal(got, []byte("sensitive-tool-argument-xyz")) {
		t.Fatalf("read = %q err=%v", got, err)
	}
	_ = b.Close()
	for i, c := range payload {
		if c != 0 {
			t.Fatalf("payload byte %d was not cleared: %d", i, c)
		}
	}
}

// backpressureWriter simulates a real net/http ResponseWriter whose Write or
// FlushError blocks under downstream TCP backpressure until SetWriteDeadline
// advances to <= now.
type backpressureWriter struct {
	header http.Header

	blockInFlush    bool
	blockInWrite    bool
	flushErr        error
	failFlushAfterN int

	blockedCh chan struct{}
	unblockCh chan struct{}

	mu          sync.Mutex
	status      int
	writes      int
	flushes     int
	deadlines   []time.Time
	blockedOnce sync.Once
	unblockOnce sync.Once
}

func newBackpressureWriter() *backpressureWriter {
	return &backpressureWriter{
		header:    make(http.Header),
		blockedCh: make(chan struct{}),
		unblockCh: make(chan struct{}),
	}
}

func (w *backpressureWriter) Header() http.Header { return w.header }

func (w *backpressureWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = code
	}
	w.mu.Unlock()
}

func (w *backpressureWriter) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.deadlines = append(w.deadlines, t)
	w.mu.Unlock()
	if !t.IsZero() && !t.After(time.Now().Add(50*time.Millisecond)) {
		w.unblockOnce.Do(func() { close(w.unblockCh) })
	}
	return nil
}

func (w *backpressureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = http.StatusOK
	}
	w.writes++
	block := w.blockInWrite
	w.mu.Unlock()
	if block {
		w.blockedOnce.Do(func() { close(w.blockedCh) })
		<-w.unblockCh
		return 0, os.ErrDeadlineExceeded
	}
	return len(p), nil
}

func (w *backpressureWriter) FlushError() error {
	w.mu.Lock()
	w.flushes++
	n := w.flushes
	afterN := w.failFlushAfterN
	ferr := w.flushErr
	block := w.blockInFlush
	w.mu.Unlock()
	if ferr != nil && (afterN == 0 || n > afterN) {
		return ferr
	}
	if block && (afterN == 0 || n > afterN) {
		w.blockedOnce.Do(func() { close(w.blockedCh) })
		<-w.unblockCh
		return os.ErrDeadlineExceeded
	}
	return nil
}

func (w *backpressureWriter) snapshotDeadlines() ([]time.Time, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]time.Time(nil), w.deadlines...), w.writes
}

func TestForwardDownstreamBackpressureCancelAndFlushError(t *testing.T) {
	b := testBinding("srv1", "caller1")

	t.Run("cancel unblocks FlushError via write deadline and resets deadline", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			rc := http.NewResponseController(w)
			for i := 0; i < 5; i++ {
				if r.Context().Err() != nil {
					return
				}
				_, _ = fmt.Fprintf(w, "data: {\"n\":%d}\n\n", i)
				_ = rc.Flush()
			}
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 30*time.Second, 8)
		bw := newBackpressureWriter()
		bw.blockInFlush = true
		rec := &recordedCall{}
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
			f.Serve(bw, req, b, testHooks(up.URL+"/mcp", "tok", b, rec))
		}()

		select {
		case <-bw.blockedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("handler never reached blocked FlushError")
		}

		f.Cancel("srv1", "caller1")

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Serve blocked in FlushError after Cancel")
		}

		deadlines, writes := bw.snapshotDeadlines()
		if len(deadlines) < 3 {
			t.Fatalf("expected bind, cancel-advance, and reset deadlines; got %v", deadlines)
		}
		if deadlines[0].IsZero() {
			t.Fatalf("initial write deadline was zero")
		}
		if !deadlines[len(deadlines)-1].IsZero() {
			t.Fatalf("final write deadline was not reset to zero: %v", deadlines)
		}
		if writes != 0 {
			t.Fatalf("FlushError on header flush was not terminal; writes=%d", writes)
		}
		calls, status, _ := rec.snapshot()
		if calls != 1 || status != http.StatusOK {
			t.Fatalf("record = (%d, %d), want (1, 200)", calls, status)
		}
		f.mu.Lock()
		activeLeft := len(f.active)
		f.mu.Unlock()
		if activeLeft != 0 {
			t.Fatalf("active slot leaked: %d", activeLeft)
		}
	})

	t.Run("cancel unblocks Write under backpressure and resets deadline", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"big":"payload"}}`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 30*time.Second, 8)
		bw := newBackpressureWriter()
		bw.blockInWrite = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
			f.Serve(bw, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		}()

		select {
		case <-bw.blockedCh:
		case <-time.After(3 * time.Second):
			t.Fatal("handler never reached blocked Write")
		}

		f.Cancel("", "")

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("Serve blocked in Write after Cancel")
		}

		deadlines, _ := bw.snapshotDeadlines()
		if len(deadlines) < 3 || !deadlines[len(deadlines)-1].IsZero() {
			t.Fatalf("write deadlines not bound/advanced/reset: %v", deadlines)
		}
	})

	t.Run("non-ErrNotSupported FlushError terminates SSE stream immediately", func(t *testing.T) {
		var sentChunks atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			rc := http.NewResponseController(w)
			for i := 0; i < 10; i++ {
				if r.Context().Err() != nil {
					return
				}
				sentChunks.Add(1)
				_, _ = fmt.Fprintf(w, "data: {\"n\":%d}\n\n", i)
				_ = rc.Flush()
			}
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		bw := newBackpressureWriter()
		bw.flushErr = io.ErrClosedPipe
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f.Serve(bw, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))

		deadlines, writes := bw.snapshotDeadlines()
		if writes != 0 {
			t.Fatalf("FlushError did not terminate immediately; writes=%d", writes)
		}
		if len(deadlines) < 2 || !deadlines[len(deadlines)-1].IsZero() {
			t.Fatalf("write deadline not reset after flush error: %v", deadlines)
		}

		// Also verify mid-stream FlushError (after header flush succeeds, on chunk 1 flush)
		// terminates copyStream immediately without writing subsequent chunks.
		chunkGate := make(chan struct{})
		up2 := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			rc := http.NewResponseController(w)
			_, _ = io.WriteString(w, "data: {\"n\":1}\n\n")
			_ = rc.Flush()
			select {
			case <-r.Context().Done():
				return
			case <-chunkGate:
			}
			_, _ = io.WriteString(w, "data: {\"n\":2}\n\n")
			_ = rc.Flush()
		}))
		defer up2.Close()
		defer close(chunkGate)

		f2 := NewForwarder(up2.Client(), 1<<20, 5*time.Second, 8)
		bw2 := newBackpressureWriter()
		bw2.failFlushAfterN = 1 // allow header flush, fail on chunk 1 flush
		bw2.flushErr = io.ErrClosedPipe
		req2 := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		f2.Serve(bw2, req2, b, testHooks(up2.URL+"/mcp", "tok", b, nil))

		deadlines2, writes2 := bw2.snapshotDeadlines()
		if writes2 != 1 {
			t.Fatalf("mid-stream FlushError did not stop after chunk 1; writes=%d", writes2)
		}
		if len(deadlines2) < 2 || !deadlines2[len(deadlines2)-1].IsZero() {
			t.Fatalf("write deadline not reset after mid-stream flush error: %v", deadlines2)
		}
	})
}
