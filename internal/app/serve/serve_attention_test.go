package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func attentionHandlerFixture(t *testing.T) (*serveServer, *session.SQLiteStore, string, session.AttentionState) {
	t.Helper()
	store := sessiontest.New(t)
	ctx := context.Background()
	sessionID := session.NewID()
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sessionID, Provider: "test", Model: "test", Origin: session.OriginWeb, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	lease, err := store.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: "resp_attention", SessionID: sessionID, RunEpoch: 1, OwnerInstanceID: "owner", StartedAt: time.Now()})
	must.NoErr(t, err)
	state, err := store.FinalizeResponseRun(ctx, session.ResponseRunTerminal{ResponseID: "resp_attention", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: session.ResponseRunCompleted, FinalRev: 3})
	must.NoErr(t, err)
	return &serveServer{store: store}, store, sessionID, state
}

func TestSessionAttentionSeenHandlerRequiresExactStoreAndSequence(t *testing.T) {
	srv, _, sessionID, state := attentionHandlerFixture(t)
	request := func(body any) *httptest.ResponseRecorder {
		data, _ := json.Marshal(body)
		req := webtest.JSON(http.MethodPost, "/v1/sessions/"+sessionID+"/attention/seen", string(data))
		rr := httptest.NewRecorder()
		srv.handleSessionAttentionSeen(rr, req, sessionID)
		return rr
	}
	if rr := request(map[string]any{"store_instance_id": state.StoreInstanceID, "through_seq": state.LatestAttentionSeq + 1}); rr.Code != http.StatusConflict {
		t.Fatalf("over-latest status = %d, body=%s", rr.Code, rr.Body.String())
	}
	if rr := request(map[string]any{"store_instance_id": "store_replaced", "through_seq": state.LatestAttentionSeq}); rr.Code != http.StatusConflict {
		t.Fatalf("store mismatch status = %d", rr.Code)
	}
	rr := request(map[string]any{"store_instance_id": state.StoreInstanceID, "through_seq": state.LatestAttentionSeq})
	webtest.Status(t, rr, http.StatusOK, "seen")
	var response session.AttentionState
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &response))
	if response.Unseen || response.SeenThroughSeq != state.LatestAttentionSeq {
		t.Fatalf("seen response = %+v", response)
	}
}

type conflictOnceAttentionStore struct {
	session.Store
	attention session.AttentionStore
	calls     int
}

func (s *conflictOnceAttentionStore) MarkAttentionSeen(ctx context.Context, sessionID, storeID string, seq int64) (session.AttentionState, error) {
	return s.attention.MarkAttentionSeen(ctx, sessionID, storeID, seq)
}
func (s *conflictOnceAttentionStore) MarkAttentionSeenFrom(ctx context.Context, sessionID, storeID string, seq int64, source string) (session.AttentionState, error) {
	return s.attention.MarkAttentionSeenFrom(ctx, sessionID, storeID, seq, source)
}
func (s *conflictOnceAttentionStore) MarkAttentionUnseen(ctx context.Context, sessionID, storeID string, seq int64) (session.AttentionState, error) {
	return s.attention.MarkAttentionUnseen(ctx, sessionID, storeID, seq)
}
func (s *conflictOnceAttentionStore) GetAttention(ctx context.Context, sessionID string) (session.AttentionState, error) {
	return s.attention.GetAttention(ctx, sessionID)
}
func (s *conflictOnceAttentionStore) ListAttention(ctx context.Context, opts session.AttentionListOptions) (session.AttentionPage, error) {
	s.calls++
	if s.calls == 1 {
		return session.AttentionPage{}, session.ErrAttentionConflict
	}
	return s.attention.ListAttention(ctx, opts)
}
func (s *conflictOnceAttentionStore) StoreInstanceID(ctx context.Context) (string, error) {
	return s.attention.StoreInstanceID(ctx)
}

func TestSessionsStatusRetriesDurableRunningSnapshotConflict(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sessionID := session.NewID()
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sessionID, Provider: "test", Model: "test", Origin: session.OriginWeb, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	must.NoErr(t, must.ErrOf(store.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: "running-response", SessionID: sessionID,
		RunEpoch: 1, OwnerInstanceID: "other-process", StartedAt: time.Now()})))
	wrapped := &conflictOnceAttentionStore{Store: store, attention: store}
	srv := &serveServer{store: wrapped}
	recorder := webtest.Serve(srv.handleSessionsStatus, httptest.NewRequest(http.MethodGet, "/v1/sessions/status", nil))
	if recorder.Code != http.StatusOK || wrapped.calls < 2 || !bytes.Contains(recorder.Body.Bytes(), []byte(`"active_run":true`)) {
		t.Fatalf("conflict retry status=%d calls=%d body=%s", recorder.Code, wrapped.calls, recorder.Body.String())
	}
}

func TestSessionsStatusDoesNotAdvertiseNonLocalDurableResponseStream(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sessionID := session.NewID()
	must.NoErr(t, store.Create(ctx, &session.Session{ID: sessionID, Provider: "test", Model: "test", Origin: session.OriginWeb, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	must.NoErr(t, must.ErrOf(store.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: "remote-response", SessionID: sessionID,
		RunEpoch: 1, OwnerInstanceID: "other-process", StartedAt: time.Now()})))
	srv := &serveServer{store: store}
	recorder := webtest.Serve(srv.handleSessionsStatus, httptest.NewRequest(http.MethodGet, "/v1/sessions/status", nil))
	webtest.Status(t, recorder, http.StatusOK)
	var payload struct {
		Sessions []struct {
			ID               string `json:"id"`
			ActiveRun        bool   `json:"active_run"`
			ActiveResponseID string `json:"active_response_id"`
		} `json:"sessions"`
	}
	must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &payload))
	if len(payload.Sessions) != 1 || !payload.Sessions[0].ActiveRun || payload.Sessions[0].ActiveResponseID != "" {
		t.Fatalf("durable non-local status = %+v", payload.Sessions)
	}
}

func TestAttentionHandlersReportUnsupportedStore(t *testing.T) {
	srv := &serveServer{}
	snapshot := webtest.Serve(srv.handleAttention, httptest.NewRequest(http.MethodGet, "/v1/attention?kind=unseen", nil))
	webtest.Status(t, snapshot, http.StatusNotImplemented, "snapshot")
	seen := httptest.NewRecorder()
	req := webtest.JSON(http.MethodPost, "/v1/sessions/session/attention/seen", `{"store_instance_id":"store","through_seq":1}`)
	srv.handleSessionAttentionSeen(seen, req, "session")
	webtest.Status(t, seen, http.StatusNotImplemented, "seen")
}

func TestSelectedWebSessionIncludesAttentionVisitGate(t *testing.T) {
	srv, _, sessionID, state := attentionHandlerFixture(t)
	selected, err := srv.selectedWebSession(context.Background(), sessionID, nil)
	must.NoErr(t, err)
	if selected == nil || selected.AttentionStoreInstanceID != state.StoreInstanceID ||
		selected.AttentionSeq != state.LatestAttentionSeq || selected.AttentionFinalRev != 3 || !selected.AttentionUnseen {
		t.Fatalf("selected attention projection = %+v, marker=%+v", selected, state)
	}
}

func TestAttentionSnapshotHandlerETagAndNoTranscriptContent(t *testing.T) {
	srv, _, _, _ := attentionHandlerFixture(t)
	rr := webtest.Serve(srv.handleAttention, httptest.NewRequest(http.MethodGet, "/v1/attention?kind=unseen&limit=1", nil))
	webtest.Status(t, rr, http.StatusOK, "snapshot")
	if rr.Header().Get("ETag") == "" {
		t.Fatal("missing ETag")
	}
	if bytes.Contains(rr.Body.Bytes(), []byte("messages")) || bytes.Contains(rr.Body.Bytes(), []byte("transcript_content")) {
		t.Fatalf("snapshot leaked transcript fields: %s", rr.Body.String())
	}
	revalidate := httptest.NewRequest(http.MethodGet, "/v1/attention?kind=unseen&limit=1", nil)
	revalidate.Header.Set("If-None-Match", rr.Header().Get("ETag"))
	notModified := webtest.Serve(srv.handleAttention, revalidate)
	webtest.Status(t, notModified, http.StatusNotModified, "revalidation")
}

func TestSessionAttentionUnseenHTTP(t *testing.T) {
	for _, tc := range []struct {
		name, method, contentType, sessionID, body string
		want                                       int
	}{
		{name: "success", want: 200},
		{name: "malformed", body: `{`, want: 400},
		{name: "zero", body: `{"store_instance_id":"store","through_seq":0}`, want: 400},
		{name: "unknown-field", body: `{"store_instance_id":"store","through_seq":1,"source":"web"}`, want: 400},
		{name: "missing", sessionID: "missing", want: 404},
		{name: "wrong-store", body: `{"store_instance_id":"wrong","through_seq":1}`, want: 409},
		{name: "content-type", contentType: "text/plain", want: 415},
		{name: "method", method: http.MethodGet, want: 405},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, store, id, latest := attentionHandlerFixture(t)
			must.NoErr(t, must.ErrOf(store.MarkAttentionSeen(context.Background(), id, latest.StoreInstanceID, latest.LatestAttentionSeq)))
			body := tc.body
			if body == "" {
				data, _ := json.Marshal(markAttentionSeenRequest{StoreInstanceID: latest.StoreInstanceID, ThroughSeq: latest.LatestAttentionSeq})
				body = string(data)
			}
			method := tc.method
			if method == "" {
				method = http.MethodPost
			}
			contentType := tc.contentType
			if contentType == "" {
				contentType = "application/json"
			}
			if tc.sessionID != "" {
				id = tc.sessionID
			}
			r := httptest.NewRequest(method, "/v1/sessions/"+id+"/attention/unseen", bytes.NewBufferString(body))
			r.Header.Set("Content-Type", contentType)
			w := httptest.NewRecorder()
			if !srv.routeSessionCore(w, r, id, id, "attention/unseen") {
				t.Fatal("unseen route not registered")
			}
			webtest.Status(t, w, tc.want)
			if tc.want == 200 {
				var state session.AttentionState
				must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &state))
				if !state.Unseen || state.SeenThroughSeq != 0 || state.SeenRev != 2 || state.SeenSource != "manual" {
					t.Fatalf("unseen=%+v", state)
				}
			}
		})
	}
}

func TestSessionAttentionSeenSourceHeader(t *testing.T) {
	for _, source := range []string{"web", "hub", "unknown"} {
		t.Run(source, func(t *testing.T) {
			srv, store, id, latest := attentionHandlerFixture(t)
			data, _ := json.Marshal(markAttentionSeenRequest{StoreInstanceID: latest.StoreInstanceID, ThroughSeq: latest.LatestAttentionSeq})
			r := webtest.JSON(http.MethodPost, "/v1/sessions/"+id+"/attention/seen", string(data))
			r.Header.Set("X-Term-LLM-Attention-Source", source)
			w := httptest.NewRecorder()
			srv.handleSessionAttentionSeen(w, r, id)
			webtest.Status(t, w, 200)
			state, err := store.GetAttention(context.Background(), id)
			want := source
			if source == "unknown" {
				want = ""
			}
			if err != nil || state.SeenSource != want || state.SeenRev != 1 {
				t.Fatalf("source state=%+v err=%v", state, err)
			}
		})
	}
}
