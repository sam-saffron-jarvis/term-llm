package serve

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	planpkg "github.com/term-llm/term-llm/internal/plan"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

type sessionStatePlanStore struct {
	session.NoopStore
	snapshots map[string]planpkg.Snapshot
	versions  map[string]int64
	messages  map[string][]session.Message
	loadErr   error
}

func newSessionStatePlanStore() *sessionStatePlanStore {
	return &sessionStatePlanStore{
		snapshots: make(map[string]planpkg.Snapshot),
		versions:  make(map[string]int64),
		messages:  make(map[string][]session.Message),
	}
}

func (s *sessionStatePlanStore) LoadPlanSnapshot(_ context.Context, sessionID string) (planpkg.Snapshot, int64, error) {
	if s.loadErr != nil {
		return planpkg.Snapshot{}, 0, s.loadErr
	}
	return s.snapshots[sessionID], s.versions[sessionID], nil
}

func (s *sessionStatePlanStore) GetMessages(_ context.Context, sessionID string, _, _ int) ([]session.Message, error) {
	return append([]session.Message(nil), s.messages[sessionID]...), nil
}

func (s *sessionStatePlanStore) SavePlanSnapshot(_ context.Context, sessionID string, snapshot planpkg.Snapshot) (int64, error) {
	s.versions[sessionID]++
	s.snapshots[sessionID] = snapshot
	return s.versions[sessionID], nil
}

func (s *sessionStatePlanStore) DeletePlanSnapshot(_ context.Context, sessionID string) error {
	delete(s.snapshots, sessionID)
	delete(s.versions, sessionID)
	return nil
}

func getSessionStateResponse(t *testing.T, store session.Store, sessionID string) map[string]json.RawMessage {
	t.Helper()
	srv := &serveServer{store: store}
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sessionID+"/state", nil))
	webtest.Status(t, rr, http.StatusOK)
	var response map[string]json.RawMessage
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &response), "decode response")
	return response
}

type currentPlanResponse struct {
	Version     int64          `json:"version"`
	Steps       []planpkg.Step `json:"steps"`
	Explanation string         `json:"explanation,omitempty"`
}

type stateRevisionRaceStore struct {
	session.NoopStore
	rev     int64
	onRead  func()
	readRev bool
}

func (s *stateRevisionRaceStore) GetTranscriptIndex(context.Context, string) (int64, []session.TranscriptIndexItem, error) {
	return s.rev, nil, nil
}

func (s *stateRevisionRaceStore) GetTranscriptSnapshot(context.Context, string) (session.TranscriptSnapshot, error) {
	return session.TranscriptSnapshot{Rev: s.rev}, nil
}

func (s *stateRevisionRaceStore) GetMessagesByTranscriptRanges(context.Context, string, []session.TranscriptRange) (int64, []session.Message, error) {
	return s.rev, nil, nil
}

func (s *stateRevisionRaceStore) TranscriptRev(context.Context, string) (int64, error) {
	if !s.readRev {
		s.readRev = true
		if s.onRead != nil {
			s.onRead()
		}
	}
	return s.rev, nil
}

func (s *stateRevisionRaceStore) TranscriptVersioned() bool { return true }

func TestHandleSessionStateSamplesTranscriptRevisionAfterActiveRun(t *testing.T) {
	const (
		sessionID  = "session-state-revision-race"
		responseID = "resp-state-revision-race"
		finalRev   = int64(46)
	)
	manager := newServeResponseRunManager()
	defer manager.Close()
	manager.setActiveRun(sessionID, responseID)
	store := &stateRevisionRaceStore{rev: finalRev}
	store.onRead = func() {
		// Model finalization between the two state samples: durable revision is
		// already final when active ownership is cleared.
		manager.clearActiveRun(sessionID, responseID)
	}
	srv := &serveServer{store: store, responseRuns: manager}
	rr := webtest.Serve(srv.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+sessionID+"/state", nil))
	webtest.Status(t, rr, http.StatusOK)
	var response struct {
		ActiveRun        bool   `json:"active_run"`
		ActiveResponseID string `json:"active_response_id"`
		TranscriptRev    int64  `json:"transcript_rev"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &response), "decode response")
	if !response.ActiveRun || response.ActiveResponseID != responseID || response.TranscriptRev != finalRev {
		t.Fatalf("state sample = %+v, want active ownership paired with final transcript_rev %d", response, finalRev)
	}
	if got := manager.activeRunID(sessionID); got != "" {
		t.Fatalf("race fixture left active run %q after revision read", got)
	}
}

func TestHandleSessionStateReturnsLatestAuthoritativePlan(t *testing.T) {
	store := newSessionStatePlanStore()
	first := planpkg.Snapshot{Plan: []planpkg.Step{
		{Step: "Inspect flow", Status: planpkg.StatusInProgress},
		{Step: "Add tests", Status: planpkg.StatusPending},
	}}
	latest := planpkg.Snapshot{Explanation: "  Ready to implement.  ", Plan: []planpkg.Step{
		{Step: "  Inspect flow  ", Status: planpkg.StatusCompleted},
		{Step: "Add tests", Status: planpkg.StatusInProgress},
	}}
	must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(context.Background(), "session-a", first)), "save first plan")
	version, err := store.SavePlanSnapshot(context.Background(), "session-a", latest)
	must.NoErr(t, err, "save latest plan")

	response := getSessionStateResponse(t, store, "session-a")
	raw, ok := response["current_plan"]
	if !ok {
		t.Fatal("current_plan field omitted for capable store")
	}
	var got currentPlanResponse
	must.NoErr(t, json.Unmarshal(raw, &got), "decode current_plan")
	want := currentPlanResponse{
		Version: version,
		Steps: []planpkg.Step{
			{Step: "Inspect flow", Status: planpkg.StatusCompleted},
			{Step: "Add tests", Status: planpkg.StatusInProgress},
		},
		Explanation: "Ready to implement.",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("current_plan = %#v, want %#v", got, want)
	}
}

func TestHandleSessionStatePlanCapabilitySemantics(t *testing.T) {
	t.Run("capable absent and cleared are null", func(t *testing.T) {
		store := newSessionStatePlanStore()
		response := getSessionStateResponse(t, store, "session-a")
		if raw, ok := response["current_plan"]; !ok || string(raw) != "null" {
			t.Fatalf("current_plan = %q, present=%v; want explicit null", raw, ok)
		}

		must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(context.Background(), "session-a", planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Work", Status: planpkg.StatusCompleted}}})), "save plan")
		must.NoErr(t, store.DeletePlanSnapshot(context.Background(), "session-a"), "clear plan")
		response = getSessionStateResponse(t, store, "session-a")
		if raw, ok := response["current_plan"]; !ok || string(raw) != "null" {
			t.Fatalf("current_plan after clear = %q, present=%v; want explicit null", raw, ok)
		}
	})

	t.Run("unsupported store omits field", func(t *testing.T) {
		response := getSessionStateResponse(t, &session.NoopStore{}, "session-a")
		if raw, ok := response["current_plan"]; ok {
			t.Fatalf("current_plan = %s; want field omitted", raw)
		}
	})

	t.Run("capable logged store returns plan", func(t *testing.T) {
		base := newSessionStatePlanStore()
		version, err := base.SavePlanSnapshot(context.Background(), "session-a", planpkg.Snapshot{
			Plan: []planpkg.Step{{Step: "Wrapped plan", Status: planpkg.StatusInProgress}},
		})
		must.NoErr(t, err, "save plan")
		response := getSessionStateResponse(t, session.NewLoggingStore(base, nil), "session-a")
		var got currentPlanResponse
		must.NoErr(t, json.Unmarshal(response["current_plan"], &got), "decode current_plan")
		if got.Version != version || len(got.Steps) != 1 || got.Steps[0].Step != "Wrapped plan" {
			t.Fatalf("current_plan = %#v, want delegated wrapped plan at version %d", got, version)
		}
	})

	t.Run("unsupported logged store omits field", func(t *testing.T) {
		store := session.NewLoggingStore(&session.NoopStore{}, nil)
		response := getSessionStateResponse(t, store, "session-a")
		if raw, ok := response["current_plan"]; ok {
			t.Fatalf("current_plan = %s; want field omitted", raw)
		}
	})

	t.Run("load failure is not an authoritative clear", func(t *testing.T) {
		store := newSessionStatePlanStore()
		store.loadErr = errors.New("read failed")
		response := getSessionStateResponse(t, store, "session-a")
		if raw, ok := response["current_plan"]; ok {
			t.Fatalf("current_plan = %s; want field omitted on read failure", raw)
		}
	})
}

func TestHandleSessionStateReturnsPlanWhenRestoredTranscriptPageOmitsCompactedToolCall(t *testing.T) {
	store := newSessionStatePlanStore()
	must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(context.Background(), "session-restored", planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Survives compaction", Status: planpkg.StatusInProgress}}})), "save restored plan")
	// Simulate a freshly restored server whose loaded transcript page contains
	// only a compaction tail marker, not the historical update_plan call.
	store.messages["session-restored"] = []session.Message{{
		ID:             99,
		Sequence:       400,
		Role:           "assistant",
		CompactionTail: true,
	}}

	response := getSessionStateResponse(t, store, "session-restored")
	var got currentPlanResponse
	must.NoErr(t, json.Unmarshal(response["current_plan"], &got), "decode current_plan")
	if got.Version != 1 || len(got.Steps) != 1 || got.Steps[0].Step != "Survives compaction" {
		t.Fatalf("current_plan = %#v, want restored authoritative snapshot", got)
	}
}

func TestHandleSessionStateKeepsPlansIsolatedFromTranscriptAndSessions(t *testing.T) {
	store := newSessionStatePlanStore()
	must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(context.Background(), "session-a", planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Only A", Status: planpkg.StatusCompleted}}})), "save session-a plan")
	must.NoErr(t, must.ErrOf(store.SavePlanSnapshot(context.Background(), "session-b", planpkg.Snapshot{Plan: []planpkg.Step{{Step: "Only B", Status: planpkg.StatusInProgress}}})), "save session-b plan")

	for _, tc := range []struct {
		sessionID string
		wantStep  string
	}{
		{sessionID: "session-a", wantStep: "Only A"},
		{sessionID: "session-b", wantStep: "Only B"},
	} {
		t.Run(tc.sessionID, func(t *testing.T) {
			response := getSessionStateResponse(t, store, tc.sessionID)
			var got currentPlanResponse
			must.NoErr(t, json.Unmarshal(response["current_plan"], &got), "decode current_plan")
			if len(got.Steps) != 1 || got.Steps[0].Step != tc.wantStep {
				t.Fatalf("steps = %#v, want only %q", got.Steps, tc.wantStep)
			}
		})
	}
}
