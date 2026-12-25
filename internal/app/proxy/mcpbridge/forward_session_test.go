package mcpbridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestForwardOpaqueSessionLifecycleAndDELETE(t *testing.T) {
	var (
		mu             sync.Mutex
		seenSessions   []string
		deletedSession string
		upstreamHits   atomic.Int32
	)
	const rawUpstreamID = "up-secret-session-42"

	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		sid := r.Header.Get("Mcp-Session-Id")
		if r.Method == http.MethodDelete {
			mu.Lock()
			deletedSession = sid
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return
		}
		mu.Lock()
		seenSessions = append(seenSessions, sid)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", rawUpstreamID)
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"ok":true}}`)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
	b := testBinding("srv1", "caller1")

	// 1. Initialize without session handle -> receives opaque handle != rawUpstreamID.
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize"}`))
	f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
	webtest.Status(t, rr, http.StatusOK, "init")
	handle := rr.Header().Get("Mcp-Session-Id")
	if handle == "" || handle == rawUpstreamID || !forwardValidSessionID(handle) {
		t.Fatalf("opaque handle = %q (raw=%q)", handle, rawUpstreamID)
	}

	// 2. Follow-up POST with opaque handle sends rawUpstreamID upstream and echoes opaque handle.
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`))
	req.Header.Set("Mcp-Session-Id", handle)
	f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
	if rr.Code != http.StatusOK || rr.Header().Get("Mcp-Session-Id") != handle {
		t.Fatalf("follow-up: code=%d sid=%q want=%q", rr.Code, rr.Header().Get("Mcp-Session-Id"), handle)
	}

	// 3. Sending raw upstream ID directly must fail with 404 without hitting upstream.
	beforeHits := upstreamHits.Load()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
	req.Header.Set("Mcp-Session-Id", rawUpstreamID)
	f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
	if rr.Code != http.StatusNotFound || upstreamHits.Load() != beforeHits {
		t.Fatalf("raw upstream ID: code=%d hits=%d (before=%d)", rr.Code, upstreamHits.Load(), beforeHits)
	}

	// 4. Cross-binding isolation: changing ANY single Binding field must return 404.
	variants := []struct {
		name string
		b    Binding
	}{
		{"server", Binding{Server: "srv2", Caller: b.Caller, Registration: b.Registration, Approval: b.Approval, Epoch: b.Epoch}},
		{"caller", Binding{Server: b.Server, Caller: "caller2", Registration: b.Registration, Approval: b.Approval, Epoch: b.Epoch}},
		{"registration", Binding{Server: b.Server, Caller: b.Caller, Registration: "reg-other", Approval: b.Approval, Epoch: b.Epoch}},
		{"approval", Binding{Server: b.Server, Caller: b.Caller, Registration: b.Registration, Approval: "app-other", Epoch: b.Epoch}},
		{"epoch", Binding{Server: b.Server, Caller: b.Caller, Registration: b.Registration, Approval: b.Approval, Epoch: "epoch-2"}},
	}
	for _, tc := range variants {
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			rr = httptest.NewRecorder()
			req = httptest.NewRequest(method, "/mcp/srv1/", strings.NewReader(`{}`))
			req.Header.Set("Mcp-Session-Id", handle)
			f.Serve(rr, req, tc.b, testHooks(up.URL+"/mcp", "tok", tc.b, nil))
			if rr.Code != http.StatusNotFound {
				t.Errorf("%s %s: code = %d, want 404", method, tc.name, rr.Code)
			}
		}
	}
	if upstreamHits.Load() != beforeHits {
		t.Fatalf("cross-binding attempts contacted upstream")
	}

	// 5. DELETE without Mcp-Session-Id -> 400.
	rr = httptest.NewRecorder()
	f.Serve(rr, httptest.NewRequest(http.MethodDelete, "/mcp/srv1/", nil), b, testHooks(up.URL+"/mcp", "tok", b, nil))
	webtest.Status(t, rr, http.StatusBadRequest, "DELETE missing header")

	// 6. Owned DELETE retires locally, sends upstream DELETE with rawUpstreamID, returns 204.
	rec := &recordedCall{}
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/mcp/srv1/", nil)
	req.Header.Set("Mcp-Session-Id", handle)
	f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, rec))
	webtest.Status(t, rr, http.StatusNoContent, "owned DELETE")
	assertIsolationHeaders(t, rr.Header())
	mu.Lock()
	gotDeleted := deletedSession
	gotSeen := append([]string(nil), seenSessions...)
	mu.Unlock()
	if gotDeleted != rawUpstreamID {
		t.Fatalf("upstream DELETE got %q, want %q", gotDeleted, rawUpstreamID)
	}
	if len(gotSeen) != 2 || gotSeen[0] != "" || gotSeen[1] != rawUpstreamID {
		t.Fatalf("upstream POST sessions = %v", gotSeen)
	}
	calls, status, n := rec.snapshot()
	if calls != 1 || status != http.StatusNoContent || n != 0 {
		t.Fatalf("DELETE record = (%d, %d, %d)", calls, status, n)
	}

	// 7. Reusing retired handle on POST or DELETE -> 404.
	for _, method := range []string{http.MethodPost, http.MethodDelete} {
		rr = httptest.NewRecorder()
		req = httptest.NewRequest(method, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Session-Id", handle)
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		if rr.Code != http.StatusNotFound {
			t.Fatalf("retired %s: code=%d, want 404", method, rr.Code)
		}
	}
}

func TestForwardSessionCollisionSwitchInvalidAndUpstream404(t *testing.T) {
	t.Run("cross-binding upstream session collision rejected with 502", func(t *testing.T) {
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "shared-broken-id")
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b1 := testBinding("srv1", "caller1")
		b2 := testBinding("srv1", "caller2")

		rr1 := httptest.NewRecorder()
		f.Serve(rr1, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b1, testHooks(up.URL+"/mcp", "tok", b1, nil))
		webtest.Status(t, rr1, http.StatusOK, "first binding")

		rr2 := httptest.NewRecorder()
		f.Serve(rr2, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b2, testHooks(up.URL+"/mcp", "tok", b2, nil))
		webtest.Status(t, rr2, http.StatusBadGateway, "collision")
		if rr2.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("collision leaked session header")
		}

		// Collision across DIFFERENT server IDs pointing to the SAME upstream resource -> 502.
		bOtherServerSameResource := testBinding("srv-alias", "caller3")
		rr3 := httptest.NewRecorder()
		f.Serve(rr3, httptest.NewRequest(http.MethodPost, "/mcp/srv-alias/", strings.NewReader(`{}`)), bOtherServerSameResource, testHooks(up.URL+"/mcp", "tok", bOtherServerSameResource, nil))
		webtest.Status(t, rr3, http.StatusBadGateway, "cross-server same-resource collision")
		if rr3.Header().Get("Mcp-Session-Id") != "" {
			t.Fatalf("cross-server same-resource collision leaked session header")
		}

		// Different upstream resource returning the same session ID must NOT false-collide.
		bDifferentPath := testBinding("srv-other-path", "caller3")
		rr4 := httptest.NewRecorder()
		f.Serve(rr4, httptest.NewRequest(http.MethodPost, "/mcp/srv-other-path/", strings.NewReader(`{}`)), bDifferentPath, testHooks(up.URL+"/mcp-v2", "tok", bDifferentPath, nil))
		if rr4.Code != http.StatusOK || rr4.Header().Get("Mcp-Session-Id") == "" {
			t.Fatalf("distinct upstream resource got code=%d sid=%q, want 200", rr4.Code, rr4.Header().Get("Mcp-Session-Id"))
		}
	})

	t.Run("mid-session upstream ID switch and invalid session header rejected with 502", func(t *testing.T) {
		var mode atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch mode.Load() {
			case 0:
				w.Header().Set("Mcp-Session-Id", "up-1")
			case 1:
				w.Header().Set("Mcp-Session-Id", "up-switched")
			case 2:
				w.Header().Set("Mcp-Session-Id", "bad id with spaces")
			case 3:
				w.Header().Add("Mcp-Session-Id", "a")
				w.Header().Add("Mcp-Session-Id", "b")
			}
			_, _ = io.WriteString(w, `{"ok":true}`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")

		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		handle := rr.Header().Get("Mcp-Session-Id")
		if rr.Code != http.StatusOK || handle == "" {
			t.Fatalf("init failed: %d", rr.Code)
		}

		// Mid-session switch -> 502.
		mode.Store(1)
		rr = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Session-Id", handle)
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusBadGateway, "switch")

		// Invalid ASCII -> 502.
		mode.Store(2)
		rr = httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusBadGateway, "invalid session")

		// Duplicate upstream session header -> 502.
		mode.Store(3)
		rr = httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusBadGateway, "dup session")
	})

	t.Run("upstream 404 retires local handle", func(t *testing.T) {
		var step atomic.Int32
		up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if step.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Mcp-Session-Id", "ephemeral-1")
				_, _ = io.WriteString(w, `{"ok":true}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"session_expired"}`)
		}))
		defer up.Close()

		f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
		b := testBinding("srv1", "caller1")

		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		handle := rr.Header().Get("Mcp-Session-Id")

		// Upstream 404 forwarded and retires handle locally.
		rr = httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Session-Id", handle)
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusNotFound, "upstream 404")

		// Subsequent request fails locally with 404 without contacting upstream.
		rr = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
		req.Header.Set("Mcp-Session-Id", handle)
		f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
		if rr.Code != http.StatusNotFound || step.Load() != 2 {
			t.Fatalf("post-retire code=%d upstreamHits=%d, want 404 and 2", rr.Code, step.Load())
		}
	})
}

func TestForwardDELETEBestEffort401AndAcquireError(t *testing.T) {
	var (
		deleteMode atomic.Int32
		seq        atomic.Int32
	)
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			switch deleteMode.Load() {
			case 1:
				w.WriteHeader(http.StatusInternalServerError)
			case 2:
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Mcp-Session-Id", fmt.Sprintf("up-del-%d", seq.Add(1)))
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
	b := testBinding("srv1", "caller1")

	mint := func() string {
		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		webtest.Status(t, rr, http.StatusOK, "mint failed")
		return rr.Header().Get("Mcp-Session-Id")
	}

	// Best-effort DELETE with upstream 500 still retires locally and returns 204.
	h1 := mint()
	deleteMode.Store(1)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodDelete, "/mcp/srv1/", nil)
	req.Header.Set("Mcp-Session-Id", h1)
	f.Serve(rr, req, b, testHooks(up.URL+"/mcp", "tok", b, nil))
	webtest.Status(t, rr, http.StatusNoContent, "upstream 500 DELETE")
	if f.hasSession(h1, b) {
		t.Fatal("handle not retired locally after upstream 500 DELETE")
	}

	// Upstream 401 on DELETE invokes h.Rejected, retires locally, returns 204.
	h2 := mint()
	deleteMode.Store(2)
	var rejectedHits atomic.Int32
	hooks := testHooks(up.URL+"/mcp", "tok", b, nil)
	hooks.Rejected = func(Target) { rejectedHits.Add(1) }
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/mcp/srv1/", nil)
	req.Header.Set("Mcp-Session-Id", h2)
	f.Serve(rr, req, b, hooks)
	if rr.Code != http.StatusNoContent || rejectedHits.Load() != 1 {
		t.Fatalf("401 DELETE: code=%d rejected=%d", rr.Code, rejectedHits.Load())
	}

	// Acquire error on DELETE retires locally and returns 503.
	h3 := mint()
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/mcp/srv1/", nil)
	req.Header.Set("Mcp-Session-Id", h3)
	f.Serve(rr, req, b, Hooks{
		Acquire: func(context.Context) (Target, error) { return Target{}, errors.New("paused") },
		Valid:   func(Binding) bool { return true },
	})
	webtest.Status(t, rr, http.StatusServiceUnavailable, "Acquire error DELETE")
	if f.hasSession(h3, b) {
		t.Fatal("handle not retired locally on Acquire error DELETE")
	}
}

func TestForwardSessionCapsIdleExpiryAndCancel(t *testing.T) {
	var seq atomic.Int32
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Mcp-Session-Id") == "" {
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("sid-%d", seq.Add(1)))
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer up.Close()

	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 8)
	f.maxSessionsPerCaller = 2
	f.maxSessionsGlobal = 3
	f.sessionIdleTTL = 5 * time.Minute
	f.now = func() time.Time { return now }

	b1 := testBinding("srv1", "caller1")
	b2 := testBinding("srv1", "caller2")

	mint := func(b Binding) (int, string) {
		rr := httptest.NewRecorder()
		f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
		return rr.Code, rr.Header().Get("Mcp-Session-Id")
	}

	code, h1 := mint(b1)
	if code != 200 || h1 == "" {
		t.Fatalf("mint 1: %d %q", code, h1)
	}
	code, h2 := mint(b1)
	if code != 200 || h2 == "" {
		t.Fatalf("mint 2: %d %q", code, h2)
	}
	// Per-caller cap (2) reached -> 503.
	if code, _ := mint(b1); code != http.StatusServiceUnavailable {
		t.Fatalf("per-caller cap got %d, want 503", code)
	}

	// caller2 can take the 3rd global slot.
	code, h3 := mint(b2)
	if code != 200 || h3 == "" {
		t.Fatalf("caller2 mint: %d %q", code, h3)
	}
	// Global cap (3) reached -> 503 without evicting existing sessions.
	b3 := testBinding("srv2", "caller3")
	if code, _ := mint(b3); code != http.StatusServiceUnavailable {
		t.Fatalf("global cap got %d, want 503", code)
	}
	if !f.hasSession(h1, b1) || !f.hasSession(h3, b2) {
		t.Fatal("global cap evicted active sessions")
	}

	// Touch h3 at +3m, advance to +6m -> h1 and h2 expire, h3 stays alive!
	now = now.Add(3 * time.Minute)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
	req.Header.Set("Mcp-Session-Id", h3)
	f.Serve(rr, req, b2, testHooks(up.URL+"/mcp", "tok", b2, nil))
	webtest.Status(t, rr, http.StatusOK, "touch h3")

	now = now.Add(3 * time.Minute) // +6m total (h1/h2 idle 6m > 5m, h3 idle 3m <= 5m)
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "/mcp/srv1/", strings.NewReader(`{}`))
	req.Header.Set("Mcp-Session-Id", h1)
	f.Serve(rr, req, b1, testHooks(up.URL+"/mcp", "tok", b1, nil))
	webtest.Status(t, rr, http.StatusNotFound, "expired h1")

	// Expired entries are pruned on demand so b3 can now allocate.
	if code, h4 := mint(b3); code != 200 || h4 == "" {
		t.Fatalf("post-expiry mint got %d %q", code, h4)
	}

	// Cancel(srv1, caller2) invalidates h3 while leaving b3 intact.
	f.Cancel("srv1", "caller2")
	if f.hasSession(h3, b2) {
		t.Fatal("Cancel did not invalidate h3")
	}
	f.Cancel("", "")
	f.mu.Lock()
	remaining := len(f.sessions)
	f.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("Cancel(\"\", \"\") left %d sessions", remaining)
	}
}

func TestForwardConcurrentRaceSessionsAndCancel(t *testing.T) {
	var seq atomic.Int32
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Mcp-Session-Id") == "" {
			w.Header().Set("Mcp-Session-Id", fmt.Sprintf("race-%d", seq.Add(1)))
		}
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	up.Config.ErrorLog = log.New(io.Discard, "", 0)
	up.StartTLS()
	defer up.Close()

	f := NewForwarder(up.Client(), 1<<20, 5*time.Second, 32)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		b := testBinding(fmt.Sprintf("srv%d", i%2), fmt.Sprintf("caller%d", i%3))
		wg.Add(1)
		go func(b Binding) {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				rr := httptest.NewRecorder()
				f.Serve(rr, httptest.NewRequest(http.MethodPost, "/mcp/"+b.Server+"/", strings.NewReader(`{}`)), b, testHooks(up.URL+"/mcp", "tok", b, nil))
				if h := rr.Header().Get("Mcp-Session-Id"); h != "" {
					rr2 := httptest.NewRecorder()
					req2 := httptest.NewRequest(http.MethodPost, "/mcp/"+b.Server+"/", strings.NewReader(`{}`))
					req2.Header.Set("Mcp-Session-Id", h)
					f.Serve(rr2, req2, b, testHooks(up.URL+"/mcp", "tok", b, nil))

					rr3 := httptest.NewRecorder()
					req3 := httptest.NewRequest(http.MethodDelete, "/mcp/"+b.Server+"/", nil)
					req3.Header.Set("Mcp-Session-Id", h)
					f.Serve(rr3, req3, b, testHooks(up.URL+"/mcp", "tok", b, nil))
				}
			}
		}(b)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			f.Cancel("srv0", "")
			f.Cancel("", "caller1")
		}
	}()
	wg.Wait()
}
