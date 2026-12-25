package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/sessionactivity"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestSessionActivityRouteReusesDirectChildProjection(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	for _, entry := range []*session.Session{
		{ID: "parent", Provider: "debug", Model: "test", Mode: session.ModeChat},
		{ID: "child", ParentID: "parent", Provider: "debug", Model: "actual-model", Mode: session.ModeChat, Status: session.StatusComplete},
		{ID: "nested", ParentID: "child", Provider: "debug", Model: "nested-model", Mode: session.ModeChat, Status: session.StatusComplete},
		{ID: "unrelated", Provider: "debug", Model: "test", Mode: session.ModeChat},
	} {
		must.NoErr(t, store.Create(ctx, entry))
	}
	must.NoErr(t, store.UpdateMetrics(ctx, "nested", 0, 0, 10, 20, 30, 40))
	runs := newServeResponseRunManager()
	defer runs.Close()
	server := &serveServer{store: store, responseRuns: runs}
	request := linkeddevices.WithDevicePrincipal(httptest.NewRequest(http.MethodGet, "/v1/sessions/parent/activity", nil), linkeddevices.DevicePrincipal{DeviceID: "phone", Scope: linkeddevices.ScopeWebV1})
	recorder := webtest.Serve(server.handleSessionByID, request)
	webtest.Status(t, recorder, http.StatusOK, "route")
	var activity sessionactivity.SessionActivityResponse
	must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &activity))
	if len(activity.Agents) != 2 || activity.JobsAvailability != "restricted" {
		t.Fatalf("activity = %+v", activity)
	}
	nested := activity.Agents[1]
	if nested.SessionID != "nested" || nested.Model != "nested-model" || nested.InputTokens != 10 || nested.OutputTokens != 20 || nested.CachedInputTokens != 30 || nested.CacheWriteTokens != 40 {
		t.Fatalf("nested projection: %+v", nested)
	}
	direct := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/parent/children", nil))
	var children struct {
		Children []childRunProjection `json:"children"`
	}
	must.NoErr(t, json.Unmarshal(direct.Body.Bytes(), &children))
	if len(children.Children) != 1 || children.Children[0].SessionID != "child" {
		t.Fatalf("direct children semantics changed: %+v", children)
	}
}

// The activity snapshot is scoped to the selected session's own descendants.
// Selecting a nested child must not show its parent, its siblings, or unrelated
// sessions, and a leaf must report no agents at all.
func TestSessionActivityScopedToChildExcludesParentAndSiblings(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	for _, entry := range []*session.Session{
		{ID: "parent", Provider: "debug", Model: "test", Mode: session.ModeChat},
		{ID: "child", ParentID: "parent", Provider: "debug", Model: "test", Mode: session.ModeChat, Status: session.StatusComplete},
		{ID: "sibling", ParentID: "parent", Provider: "debug", Model: "test", Mode: session.ModeChat, Status: session.StatusComplete},
		{ID: "nested", ParentID: "child", Provider: "debug", Model: "test", Mode: session.ModeChat, Status: session.StatusComplete},
		{ID: "unrelated", Provider: "debug", Model: "test", Mode: session.ModeChat},
	} {
		must.NoErr(t, store.Create(ctx, entry))
	}
	runs := newServeResponseRunManager()
	defer runs.Close()
	server := &serveServer{store: store, responseRuns: runs}
	agents := func(id string) []string {
		t.Helper()
		recorder := webtest.Serve(server.handleSessionByID, httptest.NewRequest(http.MethodGet, "/v1/sessions/"+id+"/activity", nil))
		if recorder.Code != http.StatusOK {
			t.Fatalf("%s activity status %d: %s", id, recorder.Code, recorder.Body.String())
		}
		var activity sessionactivity.SessionActivityResponse
		must.NoErr(t, json.Unmarshal(recorder.Body.Bytes(), &activity))
		if activity.SessionID != id {
			t.Fatalf("%s snapshot session = %q", id, activity.SessionID)
		}
		ids := make([]string, 0, len(activity.Agents))
		for _, agent := range activity.Agents {
			ids = append(ids, agent.SessionID)
		}
		sort.Strings(ids)
		return ids
	}
	if got := agents("child"); strings.Join(got, ",") != "nested" {
		t.Fatalf("scoped child activity = %v, want only its own child", got)
	}
	if got := agents("parent"); strings.Join(got, ",") != "child,nested,sibling" {
		t.Fatalf("root activity = %v, want the whole subtree", got)
	}
	if got := agents("nested"); len(got) != 0 {
		t.Fatalf("leaf activity = %v, want none", got)
	}
}
