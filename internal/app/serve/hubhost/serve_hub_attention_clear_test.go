package hubhost

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"

	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/session"
)

func openProjection(t *testing.T) *hub.AttentionProjectionStore {
	t.Helper()
	p, err := hub.OpenAttentionProjectionStore(filepath.Join(t.TempDir(), "attention.db"))
	must.NoErr(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p
}
func seedRows(t *testing.T, s *hub.AttentionProjectionStore, node, store string, a ...hub.SessionActivity) {
	t.Helper()
	must.NoErr(t, s.ReplaceNode(context.Background(), node, store, "", a))
}
func requireKeys(t *testing.T, s *hub.AttentionProjectionStore, want ...string) {
	t.Helper()
	a, _, err := s.List(context.Background())
	must.NoErr(t, err)
	got := make([]string, 0, len(a))
	for _, v := range a {
		got = append(got, v.NodeID+"/"+v.SessionID+"/"+v.Kind+fmt.Sprintf("@%d", v.AttentionSeq))
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}
func doClear(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := webtest.Serve(h.ServeHTTP, webtest.JSON(http.MethodPost, target, "{}"))
	return rec
}
func requireClear(t *testing.T, r *httptest.ResponseRecorder, cleared, failed int64) {
	t.Helper()
	webtest.Status(t, r, http.StatusOK, "clear")
	var v struct {
		Cleared int64 `json:"cleared"`
		Failed  int64 `json:"failed"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", r.Body.String(), err)
	}
	if v.Cleared != cleared || v.Failed != failed {
		t.Fatalf("clear = %d/%d, want %d/%d", v.Cleared, v.Failed, cleared, failed)
	}
}
func seenSession(path string) string {
	p := strings.TrimSuffix(path, "/attention/seen")
	return p[strings.LastIndex(p, "/")+1:]
}
func strictSeen(store string, seq map[string]int64, calls *atomic.Int64) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Term-LLM-Attention-Source") != "hub" {
			http.Error(w, "missing Hub attention source", http.StatusBadRequest)
			return
		}
		var q hubAttentionSeenRequest
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&q); err != nil {
			http.Error(w, "bad", 400)
			return
		}
		sid := seenSession(r.URL.Path)
		if q.StoreInstanceID != store || seq[sid] != q.ThroughSeq {
			wire.WriteOpenAIError(w, 409, "conflict_error", "changed")
			return
		}
		calls.Add(1)
		wire.WriteJSON(w, 200, session.AttentionState{StoreInstanceID: q.StoreInstanceID, SessionID: sid, SeenThroughSeq: q.ThroughSeq})
	}
}
func TestHubAttentionClearBulkRetryRetain(t *testing.T) {
	const n = 260
	seq := make(map[string]int64, n)
	acts := make([]hub.SessionActivity, 0, n+2)
	for i := range n {
		id := fmt.Sprintf("sess_%03d", i)
		seq[id] = int64(i + 1)
		acts = append(acts, hub.SessionActivity{SessionID: id, Kind: "terminal_unseen", AttentionSeq: int64(i + 1), TerminalAt: time.UnixMilli(1_800_000_000_000 + int64(i))})
	}
	acts = append(acts, hub.SessionActivity{SessionID: "live", Kind: "running", StartedAt: time.UnixMilli(1_799_000_000_000)},
		hub.SessionActivity{SessionID: "live", Kind: "input_required", PendingInteractionCount: 1, InteractionRequiredSince: time.UnixMilli(1_799_000_000_001)})
	var flaky atomic.Bool
	flaky.Store(true)
	var calls atomic.Int64
	srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		if seenSession(r.URL.Path) == "sess_005" && flaky.Load() {
			wire.WriteOpenAIError(w, 500, "server_error", "down")
			return
		}
		strictSeen("store-a", seq, &calls)(w, r)
	})
	store := openProjection(t)
	srv.attentionStore = store
	seedRows(t, store, "alpha", "store-a", acts...)
	seedRows(t, store, "ghost", "store-ghost", hub.SessionActivity{SessionID: "sess_ghost", Kind: "terminal_unseen", AttentionSeq: 3, TerminalAt: time.UnixMilli(3)})
	h := srv.handler()
	requireClear(t, doClear(h, "/api/attention/clear"), n-1, 2)
	requireKeys(t, store, "alpha/live/input_required@0", "alpha/live/running@0", "alpha/sess_005/terminal_unseen@6", "ghost/sess_ghost/terminal_unseen@3")
	flaky.Store(false)
	requireClear(t, doClear(h, "/api/attention/clear"), 1, 1)
	requireKeys(t, store, "alpha/live/input_required@0", "alpha/live/running@0", "ghost/sess_ghost/terminal_unseen@3")
	if calls.Load() != n {
		t.Fatalf("acks = %d, want %d", calls.Load(), n)
	}
}
func TestHubAttentionClearValidatesNodeAck(t *testing.T) {
	bad := func(sid, store string, seq int64) session.AttentionState {
		return session.AttentionState{StoreInstanceID: store, SessionID: sid, SeenThroughSeq: seq}
	}
	cases := []struct {
		name string
		ack  func(http.ResponseWriter, hubAttentionSeenRequest)
		ok   bool
	}{
		{"exact success", nil, true},
		{"http error", func(w http.ResponseWriter, _ hubAttentionSeenRequest) {
			wire.WriteOpenAIError(w, 500, "server_error", "failed")
		}, false},
		{"malformed", func(w http.ResponseWriter, _ hubAttentionSeenRequest) {
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"seen_through_seq":`)
		}, false},
		{"wrong store", func(w http.ResponseWriter, q hubAttentionSeenRequest) {
			wire.WriteJSON(w, 200, bad("sess_ack", "other", q.ThroughSeq))
		}, false},
		{"wrong session", func(w http.ResponseWriter, q hubAttentionSeenRequest) {
			wire.WriteJSON(w, 200, bad("other", q.StoreInstanceID, q.ThroughSeq))
		}, false},
		{"seq below", func(w http.ResponseWriter, q hubAttentionSeenRequest) {
			wire.WriteJSON(w, 200, bad("sess_ack", q.StoreInstanceID, q.ThroughSeq-1))
		}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var path, auth, ctype, body string
			srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
				data, _ := io.ReadAll(io.LimitReader(r.Body, 64<<10))
				var q hubAttentionSeenRequest
				_ = json.Unmarshal(data, &q)
				if c.ack == nil {
					path, auth, ctype, body = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(data)
					wire.WriteJSON(w, 200, bad("sess_ack", q.StoreInstanceID, q.ThroughSeq))
					return
				}
				c.ack(w, q)
			})
			store := openProjection(t)
			srv.attentionStore = store
			seedRows(t, store, "alpha", "store-a", hub.SessionActivity{SessionID: "sess_ack", Kind: "terminal_unseen", AttentionSeq: 5, TerminalAt: time.UnixMilli(1)})
			var wantC, wantF int64 = 1, 0
			wantKeys := []string{}
			if !c.ok {
				wantC, wantF, wantKeys = 0, 1, []string{"alpha/sess_ack/terminal_unseen@5"}
			}
			requireClear(t, doClear(srv.handler(), "/api/attention/clear"), wantC, wantF)
			requireKeys(t, store, wantKeys...)
			if c.ok && (path != "/chat/v1/sessions/sess_ack/attention/seen" || auth != "Bearer tkn-123" || ctype != "application/json" || body != `{"store_instance_id":"store-a","through_seq":5}`) {
				t.Fatalf("seen = %q %q %q %q", path, auth, ctype, body)
			}
		})
	}
}

type staleGate struct {
	phase      atomic.Int64
	started    chan struct{}
	resume     chan struct{}
	startOnce  sync.Once
	resumeOnce sync.Once
}

func (g *staleGate) stale(r *http.Request) bool {
	if g.phase.Load() != 1 {
		return g.phase.Load() == 0
	}
	g.startOnce.Do(func() { close(g.started) })
	select {
	case <-g.resume:
	case <-r.Context().Done():
	}
	return true
}
func TestHubAttentionClearStaleFetchRetriesCurrent(t *testing.T) {
	g := &staleGate{started: make(chan struct{}), resume: make(chan struct{})}
	defer g.resumeOnce.Do(func() { close(g.resume) })
	var acks, lastSeq atomic.Int64
	srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			strictSeen("store-a", map[string]int64{"sess_old": 5}, &acks)(w, r)
			lastSeq.Store(5)
			return
		}
		if r.URL.Query().Get("kind") == "input_required" {
			http.Error(w, "unsupported", 400)
			return
		}
		page := hubAttentionPage{ProtocolVersion: 1, StoreInstanceID: "store-a", SnapshotVersion: 7}
		if r.URL.Query().Get("kind") == "unseen" {
			sess, resp, seq, at := "sess_old", "resp_old", int64(5), time.UnixMilli(1_800_000_000_000)
			if !g.stale(r) {
				sess, resp, seq, at = "sess_new", "resp_new", 9, time.UnixMilli(1_800_000_100_000)
			}
			page.Items = []hubAttentionPageItem{{SessionID: sess, ResponseID: resp, Kind: "unseen", LifecycleState: "completed", Outcome: "completed", AttentionSeq: seq, FinalRev: 3, TerminalAt: at}}
		}
		_ = json.NewEncoder(w).Encode(page)
	})
	store := openProjection(t)
	srv.attentionStore = store
	ctx := context.Background()
	nodes, _ := srv.registry.Nodes()
	must.NoErr(t, srv.collectNodeAttention(ctx, nodes[0]), "prime")
	requireKeys(t, store, "alpha/sess_old/terminal_unseen@5")
	g.phase.Store(1)
	done := make(chan error, 1)
	go func() { done <- srv.collectNodeAttention(ctx, nodes[0]) }()
	<-g.started
	requireClear(t, doClear(srv.handler(), "/api/attention/clear"), 1, 0)
	requireKeys(t, store)
	g.resumeOnce.Do(func() {
		g.phase.Store(2)
		close(g.resume)
	})
	must.NoErr(t, <-done, "collect")
	requireKeys(t, store, "alpha/sess_new/terminal_unseen@9")
	if srv.attentionDiagnostics.SnapshotRetries.Load() != 1 {
		t.Fatalf("retries = %d, want 1", srv.attentionDiagnostics.SnapshotRetries.Load())
	}
	if acks.Load() != 1 || lastSeq.Load() != 5 {
		t.Fatalf("acks = %d seq = %d, want 1/5", acks.Load(), lastSeq.Load())
	}
}
func TestHubAttentionClearGuardsOriginMountAuth(t *testing.T) {
	var calls atomic.Int64
	srv := hubWithBackend(t, "/chat", strictSeen("store-a", map[string]int64{"sess_guard": 3}, &calls))
	store := openProjection(t)
	srv.attentionStore = store
	seedRows(t, store, "alpha", "store-a", hub.SessionActivity{SessionID: "sess_guard", Kind: "terminal_unseen", AttentionSeq: 3, TerminalAt: time.UnixMilli(1)})
	h := srv.handler()
	rec := webtest.Serve(h.ServeHTTP, httptest.NewRequest(http.MethodGet, "/api/attention/clear", nil))
	webtest.Status(t, rec, http.StatusMethodNotAllowed, "GET")
	for _, c := range []struct {
		name string
		mut  func(*http.Request)
	}{{"no JSON", func(r *http.Request) { r.Header.Del("Content-Type") }}, {"cross-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }}, {"same-site", func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }}, {"cross-origin", func(r *http.Request) { r.Header.Set("Origin", "https://hub.example") }}} {
		t.Run(c.name, func(t *testing.T) {
			q := webtest.JSON(http.MethodPost, "/api/attention/clear", "{}")
			c.mut(q)
			rec := webtest.Serve(h.ServeHTTP, q)
			webtest.Status(t, rec, http.StatusForbidden)
			requireKeys(t, store, "alpha/sess_guard/terminal_unseen@3")
		})
	}
	if calls.Load() != 0 {
		t.Fatalf("rejected reached node (%d)", calls.Load())
	}
	srv.requireAuth, srv.token, srv.basePath = true, "hub-secret", "/hub"
	h = srv.handler()
	webtest.Status(t, doClear(h, "/hub/api/attention/clear"), http.StatusUnauthorized, "unauth")
	webtest.Status(t, doClear(h, "/api/attention/clear"), http.StatusNotFound, "unmounted")
	q := webtest.JSON(http.MethodPost, "/hub/api/attention/clear", "{}")
	q.Header.Set("Authorization", "Bearer hub-secret")
	rec = webtest.Serve(h.ServeHTTP, q)
	requireClear(t, rec, 1, 0)
	requireKeys(t, store)
}
func TestHubAttentionClearNoStoreNoop(t *testing.T) {
	requireClear(t, doClear(newHubServer(nil, nil).handler(), "/api/attention/clear"), 0, 0)
}
func TestHubAttentionSupersededCollectNotFailure(t *testing.T) {
	var started, resume [2]chan struct{}
	var sOnce, rOnce [2]sync.Once
	for i := range 2 {
		started[i], resume[i] = make(chan struct{}), make(chan struct{})
	}
	var unseen, seenOK atomic.Int64
	srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			strictSeen("store-a", map[string]int64{"sess_old": 5, "sess_new": 9}, &seenOK)(w, r)
			return
		}
		if kind := r.URL.Query().Get("kind"); kind != "unseen" {
			if kind == "input_required" {
				http.Error(w, "unsupported", 400)
				return
			}
			_ = json.NewEncoder(w).Encode(hubAttentionPage{ProtocolVersion: 1, StoreInstanceID: "store-a", SnapshotVersion: 7})
			return
		}
		if n := int(unseen.Add(1)) - 1; n < 2 {
			sOnce[n].Do(func() { close(started[n]) })
			select {
			case <-resume[n]:
			case <-r.Context().Done():
			}
		}
		_ = json.NewEncoder(w).Encode(hubAttentionPage{ProtocolVersion: 1, StoreInstanceID: "store-a", SnapshotVersion: 7, Items: []hubAttentionPageItem{{SessionID: "sess_old", ResponseID: "resp_old", Kind: "unseen", LifecycleState: "completed", Outcome: "completed", AttentionSeq: 5, FinalRev: 3, TerminalAt: time.UnixMilli(1_800_000_000_000)}}})
	})
	store := openProjection(t)
	srv.attentionStore = store
	seedRows(t, store, "alpha", "store-a", hub.SessionActivity{SessionID: "sess_old", Kind: "terminal_unseen", AttentionSeq: 5, TerminalAt: time.UnixMilli(1_800_000_000_000)})
	release := func(n int) { rOnce[n].Do(func() { close(resume[n]) }) }
	defer release(0)
	defer release(1)
	done := make(chan int, 1)
	go func() { done <- srv.collectAttention(context.Background()) }()
	<-started[0]
	requireClear(t, doClear(srv.handler(), "/api/attention/clear"), 1, 0)
	seedRows(t, store, "alpha", "store-a", hub.SessionActivity{SessionID: "sess_new", Kind: "terminal_unseen", AttentionSeq: 9, TerminalAt: time.UnixMilli(1_800_000_100_000)})
	release(0)
	<-started[1]
	requireClear(t, doClear(srv.handler(), "/api/attention/clear"), 1, 0)
	release(1)
	if failures := <-done; failures != 0 {
		t.Fatalf("failures = %d, want 0", failures)
	}
	if got := srv.attentionDiagnostics.CollectorFailures.Load(); got != 0 {
		t.Fatalf("collector failures = %d, want 0", got)
	}
	st, err := store.GetSync(context.Background(), "alpha")
	must.NoErr(t, err)
	if st.LastError != "" {
		t.Fatalf("node error = %q, want none", st.LastError)
	}
	if seenOK.Load() != 2 {
		t.Fatalf("seen = %d, want 2", seenOK.Load())
	}
}
func TestHubAttentionClearSkipsUnreachableNode(t *testing.T) {
	var badCalls, goodAcks atomic.Int64
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		badCalls.Add(1)
		if h, ok := w.(http.Hijacker); ok {
			if c, _, err := h.Hijack(); err == nil {
				_ = c.Close()
			}
		}
	}))
	t.Cleanup(bad.Close)
	good := httptest.NewServer(strictSeen("store-good", map[string]int64{"sess_good": 1}, &goodAcks))
	t.Cleanup(good.Close)
	srv := newHubServer(hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{
		{ID: "bad", Name: "Bad", Source: hub.SourceConfig, URL: bad.URL, BasePath: "/chat", Token: "bad"},
		{ID: "good", Name: "Good", Source: hub.SourceConfig, URL: good.URL, BasePath: "/chat", Token: "tkn-123"},
	}}), nil)
	store := openProjection(t)
	srv.attentionStore = store
	badActs := make([]hub.SessionActivity, 0, 20)
	for i := range 20 {
		badActs = append(badActs, hub.SessionActivity{SessionID: fmt.Sprintf("bad_%02d", i), Kind: "terminal_unseen", AttentionSeq: int64(i + 1), TerminalAt: time.UnixMilli(1_800_000_000_000 + int64(i))})
	}
	seedRows(t, store, "bad", "store-bad", badActs...)
	seedRows(t, store, "good", "store-good", hub.SessionActivity{SessionID: "sess_good", Kind: "terminal_unseen", AttentionSeq: 1, TerminalAt: time.UnixMilli(1)})
	requireClear(t, doClear(srv.handler(), "/api/attention/clear"), 1, 20)
	if goodAcks.Load() != 1 {
		t.Fatalf("good = %d, want 1", goodAcks.Load())
	}
	if badCalls.Load() > 8 {
		t.Fatalf("bad calls = %d, want <=8", badCalls.Load())
	}
}

func TestHubAttentionClearUsesStoreAliasWithoutSessionRow(t *testing.T) {
	for _, registered := range []bool{false, true} {
		t.Run(fmt.Sprintf("stale alias registered=%t", registered), func(t *testing.T) {
			var calls atomic.Int64
			srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer tkn-123" {
					t.Error("clear used the stale route instead of the healthy alias")
				}
				strictSeen("store-a", map[string]int64{"done": 7}, &calls)(w, r)
			})
			nodes, _ := srv.registry.Nodes()
			if registered {
				stale := nodes[0]
				stale.ID, stale.Token = "stale", "stale-route"
				srv.registry = hub.NewRegistry(fakeHubResolver{nodes: append(nodes, stale)})
			}
			srv.attentionStore = openProjection(t)
			seedRows(t, srv.attentionStore, "stale", "store-a", hub.SessionActivity{SessionID: "done", Kind: "terminal_unseen", AttentionSeq: 7})
			must.NoErr(t, srv.attentionStore.MarkUnavailable(context.Background(), "stale", true))
			seedRows(t, srv.attentionStore, "alpha", "store-a")
			requireClear(t, doClear(srv.handler(), "/api/attention/clear"), 1, 0)
			requireKeys(t, srv.attentionStore)
			if calls.Load() != 1 {
				t.Fatalf("acknowledgements = %d, want 1", calls.Load())
			}
		})
	}
}

func TestHubAttentionSeenItem(t *testing.T) {
	for _, tc := range []struct {
		name, origin, method, body string
		want                       int
	}{
		{name: "success", want: 200},
		{name: "not-cached", body: `{"store_instance_id":"store-a","session_id":"missing","attention_seq":5}`, want: 404},
		{name: "uncached-sequence", body: `{"store_instance_id":"store-a","session_id":"done","attention_seq":6}`, want: 404},
		{name: "wrong-store", body: `{"store_instance_id":"other","session_id":"done","attention_seq":5}`, want: 404},
		{name: "cross-origin", origin: "https://elsewhere.example", want: 403},
		{name: "invalid", body: `{`, want: 400},
		{name: "method", method: http.MethodGet, want: 405},
		{name: "node-fails", want: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int64
			srv := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
				if tc.name == "node-fails" {
					http.Error(w, "failed", 500)
					return
				}
				strictSeen("store-a", map[string]int64{"done": 5}, &calls)(w, r)
			})
			srv.basePath = "/hub"
			srv.attentionStore = openProjection(t)
			seedRows(t, srv.attentionStore, "alpha", "store-a", hub.SessionActivity{SessionID: "done", Kind: "terminal_unseen", AttentionSeq: 5})
			body := tc.body
			if body == "" {
				body = `{"store_instance_id":"store-a","session_id":"done","attention_seq":5}`
			}
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			r := webtest.JSON(method, "/hub/api/attention/seen", body)
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			w := webtest.Serve(srv.handler().ServeHTTP, r)
			webtest.Status(t, w, tc.want)
			if tc.want == 200 {
				if strings.TrimSpace(w.Body.String()) != `{"cleared":1}` || calls.Load() != 1 || srv.attentionGeneration != 1 {
					t.Fatalf("ack body=%s calls=%d generation=%d", w.Body.String(), calls.Load(), srv.attentionGeneration)
				}
				requireKeys(t, srv.attentionStore)
			} else {
				if calls.Load() != 0 || srv.attentionGeneration != 0 {
					t.Fatalf("rejected ack calls=%d generation=%d", calls.Load(), srv.attentionGeneration)
				}
				requireKeys(t, srv.attentionStore, "alpha/done/terminal_unseen@5")
			}
		})
	}
}
