package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/schema"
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
		if err := json.Unmarshal([]byte(out.Content), &items); err != nil || len(items) != 2 || items[0].AgentID != a.AgentID || items[0].Output != "" || items[1].AgentID != b.AgentID || items[1].Status != "completed" || items[1].Output == "" {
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

func TestWaitAgentReturnWhenAnySkipsCollectedFastChildAndSnapshotsAllCollected(t *testing.T) {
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
	ctx := core.ContextWithSessionID(context.Background(), "replay-parent")
	a := lifecycleResult(t, lifecycleCall(t, toolA, ctx, `{"agent_name":"developer","prompt":"a","wait":0}`))
	b := lifecycleResult(t, lifecycleCall(t, toolB, ctx, `{"agent_name":"developer","prompt":"b","wait":0}`))
	<-childA.entered
	<-childB.entered
	wait := &agentControlTool{name: WaitAgentToolName, spawn: toolA}
	args := `{"agent_ids":["` + a.AgentID + `","` + b.AgentID + `"],"return_when":"any","max_wait":5}`

	// The fast child completes first and is collected by the first any wait.
	close(childB.release)
	var first []SpawnAgentResult
	if err := json.Unmarshal([]byte(lifecycleCall(t, wait, ctx, args).Content), &first); err != nil || len(first) != 2 || first[0].AgentID != a.AgentID || first[0].Output != "" || first[1].AgentID != b.AgentID || first[1].Output == "" {
		t.Fatalf("first any wait = %+v err=%v", first, err)
	}
	storedB, err := store.GetAgentRun(ctx, b.AgentID)
	if err != nil || storedB.CollectedAt.IsZero() {
		t.Fatalf("fast child was not collected: %+v %v", storedB, err)
	}

	// Repeating the same IDs must not return the already-collected fast child:
	// it waits for the remaining active sibling and returns its uncollected result.
	secondCh := make(chan core.ToolOutput, 1)
	go func() { secondCh <- lifecycleCall(t, wait, ctx, args) }()
	close(childA.release)
	var second []SpawnAgentResult
	select {
	case out := <-secondCh:
		if err := json.Unmarshal([]byte(out.Content), &second); err != nil || len(second) != 2 || second[0].AgentID != a.AgentID || second[0].Status != "completed" || second[0].Output == "" || second[1].Output != "" {
			t.Fatalf("repeated any wait = %s err=%v", out.Content, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("repeated any wait did not return remaining active child")
	}
	storedA, err := store.GetAgentRun(ctx, a.AgentID)
	if err != nil || storedA.CollectedAt.IsZero() {
		t.Fatalf("slow child was not collected: %+v %v", storedA, err)
	}

	// With every requested child already collected, return a non-waiting status
	// snapshot without re-collecting either generation.
	thirdCh := make(chan core.ToolOutput, 1)
	go func() { thirdCh <- lifecycleCall(t, wait, ctx, args) }()
	select {
	case out := <-thirdCh:
		var third []SpawnAgentResult
		if err := json.Unmarshal([]byte(out.Content), &third); err != nil || len(third) != 2 {
			t.Fatalf("all-collected snapshot = %s err=%v", out.Content, err)
		}
		ids := map[string]bool{}
		for _, item := range third {
			if item.Status != "completed" {
				t.Fatalf("all-collected snapshot item = %+v", item)
			}
			ids[item.AgentID] = true
		}
		if !ids[a.AgentID] || !ids[b.AgentID] {
			t.Fatalf("all-collected snapshot ids = %v", ids)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("all-collected any wait blocked instead of returning a snapshot")
	}
	afterA, _ := store.GetAgentRun(ctx, a.AgentID)
	afterB, _ := store.GetAgentRun(ctx, b.AgentID)
	if !afterA.CollectedAt.Equal(storedA.CollectedAt) || !afterB.CollectedAt.Equal(storedB.CollectedAt) {
		t.Fatalf("all-collected snapshot re-collected generations: A %v→%v B %v→%v", storedA.CollectedAt, afterA.CollectedAt, storedB.CollectedAt, afterB.CollectedAt)
	}
}

func TestWaitAgentReturnWhenAnySkipsProvisionallyCollectedFastChild(t *testing.T) {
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
	ctx := core.ContextWithSessionID(context.Background(), "provisional-parent")
	a := lifecycleResult(t, lifecycleCall(t, toolA, ctx, `{"agent_name":"developer","prompt":"a","wait":0}`))
	b := lifecycleResult(t, lifecycleCall(t, toolB, ctx, `{"agent_name":"developer","prompt":"b","wait":0}`))
	<-childA.entered
	<-childB.entered
	wait := &agentControlTool{name: WaitAgentToolName, spawn: toolA}
	args := `{"agent_ids":["` + a.AgentID + `","` + b.AgentID + `"],"return_when":"any","max_wait":5}`
	scopeCtx, scope := WithAgentCollectionScope(ctx)

	close(childB.release)
	var first []SpawnAgentResult
	if err := json.Unmarshal([]byte(lifecycleCall(t, wait, scopeCtx, args).Content), &first); err != nil || len(first) != 2 || first[0].AgentID != a.AgentID || first[0].Output != "" || first[1].AgentID != b.AgentID || first[1].Output == "" {
		t.Fatalf("provisional first any = %+v err=%v", first, err)
	}
	storedB, err := store.GetAgentRun(ctx, b.AgentID)
	if err != nil || !storedB.CollectedAt.IsZero() {
		t.Fatalf("provisional collection became durable early: %+v %v", storedB, err)
	}
	if provisional := scope.Provisional(); len(provisional) != 1 || provisional[0].ID != b.AgentID {
		t.Fatalf("provisional observations = %+v", provisional)
	}

	secondCh := make(chan core.ToolOutput, 1)
	go func() { secondCh <- lifecycleCall(t, wait, scopeCtx, args) }()
	close(childA.release)
	var second []SpawnAgentResult
	select {
	case out := <-secondCh:
		if err := json.Unmarshal([]byte(out.Content), &second); err != nil || len(second) != 2 || second[0].AgentID != a.AgentID || second[0].Status != "completed" || second[0].Output == "" || second[1].Output != "" {
			t.Fatalf("provisional repeated any = %s err=%v", out.Content, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("provisional repeated any did not return remaining active child")
	}
	if provisional := scope.Provisional(); len(provisional) != 2 {
		t.Fatalf("provisional observations after both = %+v", provisional)
	}
	if err := scope.Commit(context.Background(), store); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.AgentID, b.AgentID} {
		row, err := store.GetAgentRun(ctx, id)
		if err != nil || row.CollectedAt.IsZero() {
			t.Fatalf("scope commit missed %s: %+v %v", id, row, err)
		}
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
	peek := lifecycleCall(t, wait, ctx, `{"agent_ids":["running-child","done-child"],"mode":"peek"}`)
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
	if err := json.Unmarshal([]byte(snapshot.Content), &snapshotItems); err != nil || len(snapshotItems) != 2 || snapshotItems[0].Output != "" || snapshotItems[1].AgentID != "done-child" || snapshotItems[1].Status != "completed" || snapshotItems[1].Output != "done output" {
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

func TestWaitAgentValidationLeavesResultsUncollected(t *testing.T) {
	store := newWatchToolStore(t, "parent")
	ctx := ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), "parent"))
	row := session.AgentRun{ID: "done", ParentSessionID: "parent", RunGeneration: 1, Status: "completed", Output: "result", UpdatedAt: time.Now()}
	if err := store.PutAgentRun(ctx, row); err != nil {
		t.Fatal(err)
	}
	wait := &agentControlTool{name: WaitAgentToolName, spawn: newWatchTool(t, store)}
	for _, tc := range []struct{ extra, want string }{
		{`"peek":true`, "peek"},
		{`"mode":"any"`, "mode"},
		{`"max_wait":-1`, "max_wait"},
		{`"max_wait":3601`, "max_wait"},
		{`"mode":"watch","max_wait":1`, "max_wait"},
		{`"mode":"peek","max_wait":1`, "max_wait"},
		{`"mode":"peek","return_when":"any"`, "return_when"},
		{`"mode":"peek","fail_fast":true`, "fail_fast"},
		{`"mode":"watch","return_when":"any","fail_fast":true`, "fail_fast"},
		{`"return_when":"any","fail_fast":true`, "fail_fast"},
		{`"mode":"peek","note":"ignored?"`, "note"},
		{`"note":"ignored?"`, "note"},
	} {
		t.Run(tc.extra, func(t *testing.T) {
			out := lifecycleCall(t, wait, ctx, `{"agent_ids":["done"],`+tc.extra+`}`)
			if !out.IsError || !strings.Contains(out.Content, tc.want) {
				t.Fatalf("invalid wait = %+v", out)
			}
		})
	}
	stored, err := store.GetAgentRun(ctx, row.ID)
	if err != nil || !stored.CollectedAt.IsZero() {
		t.Fatalf("invalid wait collected result: %+v, %v", stored, err)
	}
	if watches, err := store.ListAgentWatches(ctx, "parent"); err != nil || len(watches) != 0 {
		t.Fatalf("invalid wait registered watches: %+v, %v", watches, err)
	}
	peek := lifecycleCall(t, wait, ctx, `{"agent_ids":["done"],"mode":"peek","return_when":"all","fail_fast":false,"max_wait":0,"note":""}`)
	if peek.IsError || !strings.Contains(peek.Content, `"status_only":true`) || strings.Contains(peek.Content, `"output"`) {
		t.Fatalf("peek with neutral defaults = %+v", peek)
	}
	// A strict provider can fill every optional argument with null. Default
	// collection must still return the ready result, not a status-only row.
	raw := json.RawMessage(`{"agent_ids":["done"],"mode":null,"return_when":null,"max_wait":null,"fail_fast":null,"note":null}`)
	params, ok := schema.StrictToolParameters(wait.Spec().Schema)
	if !ok || params["additionalProperties"] != false || len(params["required"].([]string)) != 6 {
		t.Fatalf("wait schema not lowered to strict form: %+v", params)
	}
	if lowered := schema.DropStrictNulls(wait.Spec().Schema, raw); strings.Contains(string(lowered), "null") {
		t.Fatalf("strict lowering left optional nulls in %s", lowered)
	}
	out := lifecycleCall(t, wait, ctx, string(raw))
	if out.IsError || !strings.Contains(out.Content, `"output":"result"`) {
		t.Fatalf("wait with optional nulls = %+v", out)
	}
}
