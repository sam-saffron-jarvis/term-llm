package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/hubhost"
	"github.com/term-llm/term-llm/internal/testutil/must"

	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/session"
)

func TestHubAttentionClearHighestCachedSeqOneClick(t *testing.T) {
	nodeServe, sessions, sid, first := attentionHandlerFixture(t)
	ctx := context.Background()
	mkRun := func(resp string, epoch, rev int64) session.AttentionState {
		l, err := sessions.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: resp, SessionID: sid, RunEpoch: epoch, OwnerInstanceID: "owner", StartedAt: time.Now()})
		must.NoErr(t, err)
		s, err := sessions.FinalizeResponseRun(ctx, session.ResponseRunTerminal{ResponseID: resp, OwnerInstanceID: "owner", FencingToken: l.FencingToken, Outcome: session.ResponseRunCompleted, FinalRev: rev})
		must.NoErr(t, err)
		return s
	}
	newer, newest := mkRun("resp_newer", 2, 4), mkRun("resp_newest", 3, 5)
	var ac, bc atomic.Int64
	dlg := func(c *atomic.Int64) *httptest.Server {
		b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c.Add(1)
			nodeServe.handleSessionAttentionSeen(w, r, seenSession(r.URL.Path))
		}))
		t.Cleanup(b.Close)
		return b
	}
	ab, bb := dlg(&ac), dlg(&bc)
	registry := hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{{ID: "alpha", Name: "Alpha", Source: hub.SourceConfig, URL: ab.URL, BasePath: "/chat", Token: "tkn-123"}, {ID: "beta", Name: "Beta", Source: hub.SourceConfig, URL: bb.URL, BasePath: "/chat", Token: "tkn-123"}}})
	store := openProjection(t)
	srv := hubhost.NewServer(registry, nil, hubhost.HandlerOptions{AttentionStore: store})
	seedRows(t, store, "alpha", first.StoreInstanceID, hub.SessionActivity{SessionID: sid, Kind: "terminal_unseen", AttentionSeq: first.LatestAttentionSeq, TerminalAt: time.UnixMilli(1)})
	seedRows(t, store, "beta", first.StoreInstanceID, hub.SessionActivity{SessionID: sid, Kind: "terminal_unseen", AttentionSeq: newer.LatestAttentionSeq, TerminalAt: time.UnixMilli(4)})
	must.NoErr(t, store.MarkUnavailable(ctx, "beta", false))
	// A removed registration must not hide the available route to this store.
	seedRows(t, store, "ghost", first.StoreInstanceID, hub.SessionActivity{SessionID: sid, Kind: "terminal_unseen", AttentionSeq: newer.LatestAttentionSeq})
	requireClear(t, doClear(srv.Handler(), "/api/attention/clear"), 1, 0)
	if ac.Load() != 1 || bc.Load() != 0 {
		t.Fatalf("route alpha:%d beta:%d, want 1/0", ac.Load(), bc.Load())
	}
	requireKeys(t, store)
	st, err := sessions.GetAttention(ctx, sid)
	must.NoErr(t, err)
	if st.SeenThroughSeq != newer.LatestAttentionSeq || !st.Unseen || st.LatestAttentionSeq != newest.LatestAttentionSeq {
		t.Fatalf("durable = %+v, want seen %d newest %d", st, newer.LatestAttentionSeq, newest.LatestAttentionSeq)
	}
	must.NoErr(t, must.ErrOf(sessions.Get(ctx, sid)), "conversation was removed")
}

func TestHubAttentionManualUnseenResurfacesAfterSync(t *testing.T) {
	nodeServe, sessions, id, latest := attentionHandlerFixture(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/attention" {
			nodeServe.handleAttention(w, r)
			return
		}
		nodeServe.handleSessionAttentionSeen(w, r, id)
	}))
	t.Cleanup(backend.Close)
	registry := hub.NewRegistry(fakeHubResolver{nodes: []hub.Node{{ID: "alpha", Name: "Alpha", Source: hub.SourceConfig, URL: backend.URL, Token: "tkn-123"}}})
	store := openProjection(t)
	srv := hubhost.NewServer(registry, nil, hubhost.HandlerOptions{AttentionStore: store})
	nodes, err := registry.Nodes()
	must.NoErr(t, err)
	syncNode := func() {
		t.Helper()
		must.NoErr(t, srv.CollectNodeAttention(context.Background(), nodes[0]))
	}
	key := fmt.Sprintf("alpha/%s/terminal_unseen@%d", id, latest.LatestAttentionSeq)
	syncNode()
	requireKeys(t, store, key)
	before, err := store.GetSync(context.Background(), "alpha")
	must.NoErr(t, err)
	requireClear(t, doClear(srv.Handler(), "/api/attention/clear"), 1, 0)
	requireKeys(t, store)
	// First exercise recollection after a clear, then a conditional 304 while
	// seen. A later manual reversal must invalidate that empty snapshot too.
	syncNode()
	syncNode()
	requireKeys(t, store)
	state, err := sessions.GetAttention(context.Background(), id)
	if err != nil || state.SeenSource != "hub" {
		t.Fatalf("Hub source=%+v err=%v", state, err)
	}
	must.NoErr(t, must.ErrOf(sessions.MarkAttentionUnseen(context.Background(), id, latest.StoreInstanceID, latest.LatestAttentionSeq)))
	syncNode()
	requireKeys(t, store, key)
	after, err := store.GetSync(context.Background(), "alpha")
	if err != nil || before.ETag == after.ETag {
		t.Fatalf("snapshot failed to advance: before=%+v after=%+v err=%v", before, after, err)
	}
}
