package serve

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestSessionMessageEntriesProjectPointInTimeAgentTargets(t *testing.T) {
	store := newServeRuntimeTestStore()
	store.sessions["child-1"] = &session.Session{ID: "child-1", ParentID: "parent"}
	store.sessions["child-2"] = &session.Session{ID: "child-2", ParentID: "parent"}
	store.sessions["foreign"] = &session.Session{ID: "foreign", ParentID: "other"}
	wait := `[{"agent_id":"child-2","handle":"ap9x2","label":"Test wake  delivery","agent_name":"jarvis","run_generation":1,"status":"running","output":"SECRET OUTPUT","prompt":"SECRET PROMPT"},` +
		`{"agent_id":"foreign","handle":"azzzz","label":"Foreign"},` +
		`{"agent_id":"child-1","handle":"NOT-A-HANDLE","label":"@jarvis do it","error":"SECRET ERROR"}]`
	steer := `{"agent_id":"child-1","handle":"ak7m4","label":"Old assignment","pending_label":"New assignment","intervention_disposition":"queued","steering_id":"s1","status":"running"}`
	messages := []session.Message{
		*session.NewMessage("parent", core.ToolResultMessage("wait", tools.WaitAgentToolName, wait, nil), 0),
		*session.NewMessage("parent", core.ToolResultMessage("steer", tools.ContinueAgentToolName, steer, nil), 1),
	}
	entries := (&serveServer{store: store}).sessionMessageEntries(messages)
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	waited := entries[0].Parts[0].AgentTargets
	if len(waited) != 2 || waited[0].AgentID != "child-2" || waited[0].Handle != "ap9x2" || waited[0].Label != "Test wake delivery" || waited[0].AgentName != "jarvis" || waited[0].RunGeneration != 1 {
		t.Fatalf("wait targets = %+v", waited)
	}
	if waited[1].AgentID != "child-1" || waited[1].Handle != "" || waited[1].Label != "" {
		t.Fatalf("unsafe target metadata was not dropped: %+v", waited[1])
	}
	steered := entries[1].Parts[0].AgentTargets
	if len(steered) != 1 || steered[0].Label != "Old assignment" || steered[0].InterventionDisposition != tools.InterventionQueued {
		t.Fatalf("a pending edit must not look applied: %+v", steered)
	}
	encoded, _ := json.Marshal(entries)
	for _, secret := range []string{"SECRET", "New assignment"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("projection leaked %q: %s", secret, encoded)
		}
	}
}

func TestSessionChildrenProjectCurrentAssignmentAndHandle(t *testing.T) {
	ctx := context.Background()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, s := range []*session.Session{
		{ID: "parent", Provider: "debug", Model: "fast"},
		{ID: "other", Provider: "debug", Model: "fast"},
		{ID: "child", Provider: "debug", Model: "fast", ParentID: "parent", Agent: "jarvis"},
		{ID: "plain", Provider: "debug", Model: "fast", ParentID: "parent", Agent: "developer"},
	} {
		if err := store.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	run := session.AgentRun{ID: "child", ParentSessionID: "parent", AgentName: "jarvis", Label: "Review races", RunGeneration: 1, Status: "running", OwnerInstanceID: "x", UpdatedAt: time.Now()}
	handle, err := store.CreateAgentRunWithHandle(ctx, run, session.NewAgentHandle)
	if err != nil || handle == "" {
		t.Fatalf("handle = %q, %v", handle, err)
	}
	srv := &serveServer{store: store}
	first, err := srv.projectSessionChildren(ctx, "parent")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]childRunProjection{}
	for _, item := range first.Items {
		byID[item.SessionID] = item
	}
	if got := byID["child"]; got.Label != "Review races" || got.Handle != handle {
		t.Fatalf("child projection = %+v", got)
	}
	if got := byID["plain"]; got.Label != "" || got.Handle != "" {
		t.Fatalf("legacy child projection = %+v", got)
	}
	if err := store.SetAgentRunLabel(ctx, "child", 1, "Fix queued steering"); err != nil {
		t.Fatal(err)
	}
	second, err := srv.projectSessionChildren(ctx, "parent")
	if err != nil {
		t.Fatal(err)
	}
	if second.ETag == first.ETag {
		t.Fatal("assignment change did not invalidate the child projection")
	}
	for _, item := range second.Items {
		if item.SessionID == "child" && item.Label != "Fix queued steering" {
			t.Fatalf("relabeled projection = %+v", item)
		}
	}
	if foreign, _ := srv.projectSessionChildren(ctx, "other"); len(foreign.Items) != 0 {
		t.Fatalf("foreign parent sees children: %+v", foreign.Items)
	}
}
