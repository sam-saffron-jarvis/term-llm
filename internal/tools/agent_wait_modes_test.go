package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentwait"
)

func TestWaitAgentReturnWhenAnyReturnsFirstTerminalWithoutConsumingSiblings(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	childA := &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}
	childB := &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}
	toolA := NewSpawnAgentTool(SpawnConfig{MaxParallel: 2, MaxDepth: 2}, 0)
	toolA.SetRunner(&persistentLifecycleRunner{lifecycleRunner: childA, store: store})
	toolB := NewSpawnAgentTool(SpawnConfig{MaxParallel: 2, MaxDepth: 2}, 0)
	toolB.SetRunner(&persistentLifecycleRunner{lifecycleRunner: childB, store: store})
	ctx := core.ContextWithSessionID(context.Background(), "any-parent")
	a := lifecycleResult(t, lifecycleCall(t, toolA, ctx, `{"agent_name":"developer","prompt":"a","wait":0}`))
	b := lifecycleResult(t, lifecycleCall(t, toolB, ctx, `{"agent_name":"developer","prompt":"b","wait":0}`))
	<-childA.entered
	<-childB.entered
	wait := &agentControlTool{name: WaitAgentToolName, spawn: toolA}
	var observed []session.AgentRun
	waitCtx := agentwait.WithObserver(ctx, func(row session.AgentRun) { observed = append(observed, row) })
	waited := make(chan core.ToolOutput, 1)
	go func() {
		waited <- lifecycleCall(t, wait, waitCtx, `{"agent_ids":["`+a.AgentID+`","`+b.AgentID+`"],"return_when":"any","max_wait":5}`)
	}()
	// B finishes first even though A is listed first; any must return B and
	// leave A running and uncollected.
	close(childB.release)
	select {
	case out := <-waited:
		var items []SpawnAgentResult
		if err := json.Unmarshal([]byte(out.Content), &items); err != nil || len(items) != 1 || items[0].AgentID != b.AgentID || items[0].Status != "completed" {
			t.Fatalf("any B result = %s err=%v", out.Content, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("any wait did not return when B completed")
	}
	if len(observed) != 0 {
		t.Fatalf("satisfied any wait registered active sibling ownership: %+v", observed)
	}
	storedA, err := store.GetAgentRun(ctx, a.AgentID)
	if err != nil || !storedA.CollectedAt.IsZero() {
		t.Fatalf("any consumed unreturned sibling A: %+v %v", storedA, err)
	}
	storedB, err := store.GetAgentRun(ctx, b.AgentID)
	if err != nil || storedB.CollectedAt.IsZero() {
		t.Fatalf("any did not collect returned B: %+v %v", storedB, err)
	}
	// The pending sibling can still be awaited.
	close(childA.release)
	out := lifecycleCall(t, wait, ctx, `{"agent_ids":["`+a.AgentID+`"],"return_when":"any","max_wait":5}`)
	var items []SpawnAgentResult
	if err := json.Unmarshal([]byte(out.Content), &items); err != nil || len(items) != 1 || items[0].AgentID != a.AgentID || items[0].Status != "completed" {
		t.Fatalf("later any A result = %s err=%v", out.Content, err)
	}
}

func TestWaitAgentReturnWhenAnySnapshotAndPeekAreNonDestructive(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := core.ContextWithSessionID(context.Background(), "snapshot-parent")
	media := core.MediaArtifact{Reference: "0123456789abcdef0123456789abcdef", SourcePath: filepath.Join(t.TempDir(), "shot.png"), MediaType: "image/png"}
	running := session.AgentRun{ID: "running-child", ParentSessionID: "snapshot-parent", AgentName: "developer", RunGeneration: 1, Status: "running", OwnerInstanceID: "remote-host:1:1", UpdatedAt: time.Now()}
	done := session.AgentRun{ID: "done-child", ParentSessionID: "snapshot-parent", AgentName: "developer", RunGeneration: 1, Status: "completed", StopReason: "completed", Output: "done output", Media: []core.MediaArtifact{media}, OwnerInstanceID: "finished", UpdatedAt: time.Now()}
	for _, row := range []session.AgentRun{running, done} {
		if err := store.PutAgentRun(ctx, row); err != nil {
			t.Fatal(err)
		}
	}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(&persistentLifecycleRunner{lifecycleRunner: &lifecycleRunner{}, store: store})
	wait := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	// any snapshot picks the terminal child regardless of input order and
	// leaves the other terminal sibling uncollected.
	peek := lifecycleCall(t, wait, ctx, `{"agent_ids":["running-child","done-child"],"peek":true,"max_wait":5}`)
	if len(peek.Media) != 0 {
		t.Fatalf("peek returned media: %+v", peek.Media)
	}
	var peekItems []SpawnAgentResult
	if err := json.Unmarshal([]byte(peek.Content), &peekItems); err != nil || len(peekItems) != 2 {
		t.Fatalf("peek = %s err=%v", peek.Content, err)
	}
	if peekItems[0].Status != "running_elsewhere" || peekItems[1].Status != "completed" || peekItems[1].Output != "" || peekItems[1].Error != "" || peekItems[1].AgentID != "done-child" || peekItems[1].RunGeneration != 1 || peekItems[1].WakePolicy != "none" {
		t.Fatalf("peek items = %+v", peekItems)
	}
	stored, err := store.GetAgentRun(ctx, "done-child")
	if err != nil || !stored.CollectedAt.IsZero() || len(stored.Media) != 1 {
		t.Fatalf("peek collected or removed media: %+v %v", stored, err)
	}
	snapshot := lifecycleCall(t, wait, ctx, `{"agent_ids":["running-child","done-child"],"return_when":"any","max_wait":0}`)
	var snapshotItems []SpawnAgentResult
	if err := json.Unmarshal([]byte(snapshot.Content), &snapshotItems); err != nil || len(snapshotItems) != 1 || snapshotItems[0].AgentID != "done-child" || snapshotItems[0].Status != "completed" || snapshotItems[0].Output != "done output" {
		t.Fatalf("any snapshot = %s err=%v", snapshot.Content, err)
	}
	if len(snapshot.Media) != 1 || snapshot.Media[0].Path() != media.Path() {
		t.Fatalf("snapshot media = %+v", snapshot.Media)
	}
	// A full all wait still returns the remaining running status.
	all := lifecycleCall(t, wait, ctx, `{"agent_ids":["done-child","running-child"],"max_wait":0}`)
	var allItems []SpawnAgentResult
	if err := json.Unmarshal([]byte(all.Content), &allItems); err != nil || len(allItems) != 2 || allItems[0].Status != "completed" || allItems[0].Output != "done output" || allItems[1].Status != "running_elsewhere" {
		t.Fatalf("all snapshot = %s err=%v", all.Content, err)
	}
	if invalid := lifecycleCall(t, wait, ctx, `{"agent_ids":["done-child"],"return_when":"some"}`); !invalid.IsError || !strings.Contains(invalid.Content, "return_when") {
		t.Fatalf("invalid return_when = %+v", invalid)
	}
}
