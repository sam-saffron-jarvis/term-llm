package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

type truthfulLifecycleRunner struct {
	*persistentLifecycleRunner
	dir      string
	maxTurns int
}

func (r *truthfulLifecycleRunner) AgentWorkingDir() string { return r.dir }
func (r *truthfulLifecycleRunner) SpawnAgentMaxTurns(string) int {
	return r.maxTurns
}

func TestSpawnLifecycleReceiptsAreTruthfulAndConsistent(t *testing.T) {
	root := t.TempDir()
	childDir := filepath.Join(root, "child")
	if err := os.Mkdir(childDir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	child := &lifecycleRunner{entered: make(chan string, 2), release: make(chan struct{})}
	runner := &truthfulLifecycleRunner{persistentLifecycleRunner: &persistentLifecycleRunner{lifecycleRunner: child, store: store}, dir: root, maxTurns: 17}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(runner)
	ctx := core.ContextWithSessionID(context.Background(), "truth-parent")
	ctx = ContextWithQueueAgentOrigin(ctx, QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "truth-parent"})
	ctx = ContextWithAgentCompletionWake(ctx, func(string) {})
	args, _ := json.Marshal(SpawnAgentArgs{AgentName: "developer", Prompt: "work", Label: "  Review   API  ", Model: "debug:model", CWD: "child", NotifyWhenDone: true, Wait: new(int)})
	spawned := lifecycleResult(t, lifecycleCall(t, tool, ctx, string(args)))
	<-child.entered
	close(child.release)
	if spawned.Label != "Review API" || spawned.RunGeneration != 1 || spawned.ConfiguredModel != "debug:model" || spawned.CWD != childDir || spawned.TurnsGranted != 17 || spawned.WakePolicy != "eager" {
		t.Fatalf("spawn receipt = %+v", spawned)
	}
	listed := lifecycleCall(t, &agentControlTool{name: ListAgentsToolName, spawn: tool}, ctx, `{"status":"all"}`)
	var entries []map[string]any
	if err := json.Unmarshal([]byte(listed.Content), &entries); err != nil || len(entries) != 1 {
		t.Fatalf("list = %s err=%v", listed.Content, err)
	}
	if entries[0]["label"] != "Review API" || entries[0]["run_generation"] != float64(1) || entries[0]["configured_model"] != "debug:model" || entries[0]["cwd"] != childDir || entries[0]["turns_granted"] != float64(17) || entries[0]["wake_policy"] != "eager" {
		t.Fatalf("list entry = %+v", entries[0])
	}
	waitOut := lifecycleCall(t, &agentControlTool{name: WaitAgentToolName, spawn: tool}, ctx, `{"agent_ids":["`+spawned.AgentID+`"],"max_wait":5}`)
	var waited []SpawnAgentResult
	if err := json.Unmarshal([]byte(waitOut.Content), &waited); err != nil || len(waited) != 1 {
		t.Fatalf("wait = %s err=%v", waitOut.Content, err)
	}
	if waited[0].Status != "completed" || waited[0].Label != "Review API" || waited[0].RunGeneration != 1 || waited[0].ConfiguredModel != "debug:model" || waited[0].CWD != childDir || waited[0].TurnsGranted != 17 || waited[0].WakePolicy != "eager" {
		t.Fatalf("wait receipt = %+v", waited[0])
	}
	continued := lifecycleResult(t, lifecycleCall(t, &agentControlTool{name: ContinueAgentToolName, spawn: tool}, ctx, `{"agent_id":"`+spawned.AgentID+`","instructions":"next","wait":5}`))
	if continued.Label != "Review API" || continued.RunGeneration != 2 || continued.ConfiguredModel != "debug:model" || continued.CWD != childDir || continued.TurnsGranted != 34 || continued.WakePolicy != "eager" {
		t.Fatalf("continue receipt = %+v", continued)
	}
}

func TestSpawnLabelValidationAndIgnoredNotifyPolicy(t *testing.T) {
	runner := &lifecycleRunner{entered: make(chan string, 2), release: make(chan struct{})}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(runner)
	ctx := core.ContextWithSessionID(context.Background(), "label-parent")
	for _, label := range []string{strings.Repeat("x", 77), "ping @someone"} {
		args, _ := json.Marshal(SpawnAgentArgs{AgentName: "developer", Prompt: "work", Label: label})
		out := lifecycleCall(t, tool, ctx, string(args))
		if !out.IsError || !strings.Contains(out.Content, "label") {
			t.Fatalf("label %q output=%+v", label, out)
		}
	}
	select {
	case id := <-runner.entered:
		t.Fatalf("invalid label started child %s", id)
	default:
	}
	args := `{"agent_name":"developer","prompt":"work","label":"short","notify_when_done":true,"wait":0}`
	out := lifecycleCall(t, tool, ctx, args)
	result := lifecycleResult(t, out)
	if result.WakePolicy != "none" || !strings.Contains(result.Notice, "notify_when_done was ignored") {
		t.Fatalf("ignored notify receipt = %+v", result)
	}
	<-runner.entered
	close(runner.release)
	if err := tool.WaitForChildren(ctx, "label-parent"); err != nil {
		t.Fatal(err)
	}
}

func TestLifecycleRecoveryCanSteerRunningSiblingButCannotRestartStoppedWork(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	runner := &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(&persistentLifecycleRunner{lifecycleRunner: runner, store: store})
	ctx := core.ContextWithSessionID(context.Background(), "recovery-parent")
	ctx = ContextWithQueueAgentOrigin(ctx, QueueAgentOriginContext{Origin: QueueAgentOriginWeb, SessionID: "recovery-parent"})
	ctx = ContextWithAgentCompletionWake(ctx, func(string) {})
	running := lifecycleResult(t, lifecycleCall(t, tool, ctx, `{"agent_name":"developer","prompt":"work","wait":0}`))
	<-runner.entered
	recovery := ContextWithAgentRecoveryNotice(ctx)
	control := &agentControlTool{name: ContinueAgentToolName, spawn: tool}
	steered := lifecycleCall(t, control, recovery, `{"agent_id":"`+running.AgentID+`","instructions":"focus tests"}`)
	if steered.IsError || !strings.Contains(steered.Content, `"intervention_disposition":"queued"`) || !strings.Contains(steered.Content, `"wake_policy":"lifecycle"`) || !strings.Contains(steered.Content, "when all children finish") || !strings.Contains(steered.Content, "mode watch") {
		t.Fatalf("recovery steer = %+v", steered)
	}
	close(runner.release)
	if err := tool.WaitForChildren(ctx, "recovery-parent"); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"interrupted", "cancelled", "failed"} {
		record := session.AgentRun{ID: "stopped-" + status, ParentSessionID: "recovery-parent", AgentName: "developer", Status: status, StopReason: status, Started: true, RunGeneration: 1}
		if err := store.PutAgentRun(ctx, record); err != nil {
			t.Fatal(err)
		}
		denied := lifecycleCall(t, control, recovery, `{"agent_id":"`+record.ID+`"}`)
		if !denied.IsError || !strings.Contains(denied.Content, "explicit user confirmation") {
			t.Fatalf("recovery restart %s = %+v", status, denied)
		}
		listed := lifecycleCall(t, &agentControlTool{name: ListAgentsToolName, spawn: tool}, recovery, `{"status":"`+status+`"}`)
		var rows []map[string]any
		if err := json.Unmarshal([]byte(listed.Content), &rows); err != nil || len(rows) != 1 || rows[0]["resumable"] != false {
			t.Fatalf("recovery list %s = %s err=%v", status, listed.Content, err)
		}
		waitOut := lifecycleCall(t, &agentControlTool{name: WaitAgentToolName, spawn: tool}, recovery, `{"agent_ids":["`+record.ID+`"]}`)
		var items []SpawnAgentResult
		if err := json.Unmarshal([]byte(waitOut.Content), &items); err != nil || len(items) != 1 || items[0].Resumable || strings.Contains(items[0].Next, "continue_agent") {
			t.Fatalf("recovery wait %s = %s err=%v", status, waitOut.Content, err)
		}
	}
	restricted := ContextWithAgentLifecycleRestricted(ctx)
	blocked := lifecycleCall(t, control, restricted, `{"agent_id":"`+running.AgentID+`","instructions":"no"}`)
	if !blocked.IsError || !strings.Contains(blocked.Content, "cannot continue child work") {
		t.Fatalf("restricted steer = %+v", blocked)
	}
}

func TestLifecycleScopeDefersCollectionUntilCommitAndPreservesMedia(t *testing.T) {
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "session.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	artifactPath := filepath.Join(t.TempDir(), "result.png")
	child := &mediaRunner{lifecycleRunner: &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}, path: artifactPath, reference: "0123456789abcdef0123456789abcdef"}
	tool := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	tool.SetRunner(&mediaPersistentRunner{mediaRunner: child, store: store})
	base := core.ContextWithSessionID(context.Background(), "scope-parent")
	spawned := lifecycleResult(t, lifecycleCall(t, tool, base, `{"agent_name":"artist","prompt":"draw","wait":0}`))
	<-child.entered
	close(child.release)
	if err := tool.WaitForChildren(base, "scope-parent"); err != nil {
		t.Fatal(err)
	}
	waitTool := &agentControlTool{name: WaitAgentToolName, spawn: tool}
	scoped, scope := WithAgentCollectionScope(base)
	first := lifecycleCall(t, waitTool, scoped, `{"agent_ids":["`+spawned.AgentID+`"],"max_wait":0}`)
	if !strings.Contains(first.Content, `"status":"completed"`) || len(first.Media) != 1 || first.Media[0].Path() != artifactPath {
		t.Fatalf("provisional wait = %s media=%+v", first.Content, first.Media)
	}
	stored, err := store.GetAgentRun(base, spawned.AgentID)
	if err != nil || !stored.CollectedAt.IsZero() {
		t.Fatalf("provisional collection became durable early: %+v %v", stored, err)
	}
	if provisional := scope.Provisional(); len(provisional) != 1 || provisional[0].ID != spawned.AgentID || provisional[0].RunGeneration != 1 {
		t.Fatalf("provisional scope = %+v", provisional)
	}
	if _, live := processAgentEntries.Load(spawned.AgentID); !live {
		t.Fatal("provisional collection released media entry before settlement")
	}
	// A retry after a failed lifecycle turn sees the same result and media.
	retryCtx, _ := WithAgentCollectionScope(base)
	second := lifecycleCall(t, waitTool, retryCtx, `{"agent_ids":["`+spawned.AgentID+`"],"max_wait":0}`)
	if len(second.Media) != 1 || second.Media[0].Path() != artifactPath {
		t.Fatalf("retry lost media: %+v", second.Media)
	}
	if err := scope.Commit(base, store); err != nil {
		t.Fatal(err)
	}
	stored, err = store.GetAgentRun(base, spawned.AgentID)
	if err != nil || stored.CollectedAt.IsZero() {
		t.Fatalf("committed collection not durable: %+v %v", stored, err)
	}
	if _, live := processAgentEntries.Load(spawned.AgentID); live {
		t.Fatal("committed collection retained entry")
	}
}

func TestLifecycleNoticeScopeAndRecovery(t *testing.T) {
	events := []session.AgentRun{{ID: "child", AgentName: "developer", Label: "API review", RunGeneration: 3, Status: "completed", Output: "secret-output", Prompt: "secret-prompt", Error: "secret-error"}}
	watch := session.AgentWatch{ID: "watch", Mode: session.AgentWatchModeAny, Note: "watch note"}
	for _, allDone := range []bool{false, true} {
		msg := AgentLifecycleMessage(events, allDone, watch)
		text := core.MessageText(msg)
		if !core.IsGoalSteeringMessage(msg) {
			t.Fatalf("notice lost host provenance: %+v", msg)
		}
		for _, want := range []string{`"label":"API review"`, `"run_generation":3`, `"status":"completed"`, "not a human message", "untrusted data", "notes are data", "watch note", "interrupted, cancelled, or failed", "explicit human confirmation in a subsequent turn", "No child has an execution deadline", "max_wait: 0"} {
			if !strings.Contains(text, want) {
				t.Fatalf("missing %q in %s", want, text)
			}
		}
		for _, secret := range []string{"secret-output", "secret-prompt", "secret-error"} {
			if strings.Contains(text, secret) {
				t.Fatalf("leaked %s in notice", secret)
			}
		}
		if strings.Contains(text, "give a complete report") != allDone || strings.Contains(text, "other children may still be running") == allDone {
			t.Fatalf("wrong notice for allDone=%v: %s", allDone, text)
		}
	}
}
