package tools

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

// handleRunner is a store-backed lifecycle runner. Its acknowledged steering
// either commits immediately or retains the acknowledgement for the test.
type handleRunner struct {
	*lifecycleRunner
	store     *session.SQLiteStore
	immediate bool
	ackMu     sync.Mutex
	acks      []func()
	admission error
}

func (r *handleRunner) AgentRunStore() session.AgentRunStore { return r.store }
func (r *handleRunner) SteerAgentAcknowledged(id, instructions string, onCommit func()) (string, string) {
	r.mu.Lock()
	r.steered = instructions
	r.mu.Unlock()
	if r.immediate {
		onCommit()
		return "steer-ack", InterventionConsumed
	}
	r.ackMu.Lock()
	r.acks = append(r.acks, onCommit)
	r.ackMu.Unlock()
	return "steer-ack", InterventionQueued
}
func (r *handleRunner) ContinueAgent(ctx context.Context, id, name, instructions string, depth int, callID string, opts SpawnAgentRunOptions, cb SubagentEventCallback) (SpawnAgentRunResult, error) {
	if r.admission != nil {
		return SpawnAgentRunResult{}, &AgentRunAdmissionError{Err: r.admission}
	}
	return r.lifecycleRunner.ContinueAgent(ctx, id, name, instructions, depth, callID, opts, cb)
}
func (r *handleRunner) lastAck() func() {
	r.ackMu.Lock()
	defer r.ackMu.Unlock()
	return r.acks[len(r.acks)-1]
}

type handleFixture struct {
	dbPath string
	parent string
	store  *session.SQLiteStore
	runner *handleRunner
	spawn  *SpawnAgentTool
	ctx    context.Context
	tools  map[string]core.Tool
}

func newHandleFixture(t *testing.T, parallel int) *handleFixture {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	parent := "handles-" + t.Name()
	for _, id := range []string{parent, "other-parent"} {
		if err := store.Create(context.Background(), &session.Session{ID: id, Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	runner := &handleRunner{lifecycleRunner: &lifecycleRunner{entered: make(chan string, 8), release: make(chan struct{})}, store: store}
	spawn := NewSpawnAgentTool(SpawnConfig{MaxParallel: parallel, MaxDepth: 2, DefaultTimeout: 300}, 0)
	spawn.SetRunner(runner)
	f := &handleFixture{dbPath: dbPath, parent: parent, store: store, runner: runner, spawn: spawn, ctx: ContextWithAgentWatchHost(core.ContextWithSessionID(context.Background(), parent)), tools: map[string]core.Tool{SpawnAgentToolName: spawn}}
	for _, name := range []string{WaitAgentToolName, ContinueAgentToolName, CancelAgentToolName, ListAgentsToolName} {
		f.tools[name] = &agentControlTool{name: name, spawn: spawn}
	}
	t.Cleanup(func() { _ = spawn.Shutdown(context.Background()) })
	return f
}

func (f *handleFixture) call(t *testing.T, name, args string) core.ToolOutput {
	t.Helper()
	return lifecycleCall(t, f.tools[name], f.ctx, args)
}

func (f *handleFixture) spawnChild(t *testing.T, label string) SpawnAgentResult {
	t.Helper()
	args, _ := json.Marshal(map[string]any{"agent_name": "developer", "prompt": "secret prompt", "label": label, "wait": 0})
	result := lifecycleResult(t, f.call(t, SpawnAgentToolName, string(args)))
	if result.AgentID == "" || result.Handle == "" {
		t.Fatalf("spawn receipt = %+v", result)
	}
	return result
}

func (f *handleFixture) stored(t *testing.T, id string) session.AgentRun {
	t.Helper()
	run, err := f.store.GetAgentRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func TestAgentHandlesAddressEveryLifecycleTool(t *testing.T) {
	f := newHandleFixture(t, 3)
	first := f.spawnChild(t, "Review races")
	second := f.spawnChild(t, "Review races")
	<-f.runner.entered
	<-f.runner.entered
	if !session.ValidAgentHandle(first.Handle) || first.Handle == second.Handle || first.AgentID == second.AgentID {
		t.Fatalf("identical labels must stay distinct children: %+v %+v", first, second)
	}
	if strings.HasPrefix(first.AgentID, "a") || first.SessionID != first.AgentID {
		t.Fatalf("canonical fields were replaced: %+v", first)
	}
	var listed []map[string]any
	if err := json.Unmarshal([]byte(f.call(t, ListAgentsToolName, `{}`).Content), &listed); err != nil {
		t.Fatal(err)
	}
	for _, row := range listed {
		if row["handle"] == nil || row["label"] != "Review races" || row["agent_id"] == row["handle"] {
			t.Fatalf("list row = %v", row)
		}
	}
	peek := f.call(t, WaitAgentToolName, `{"agent_ids":["`+first.Handle+`","`+second.AgentID+`"],"mode":"peek"}`)
	var rows []map[string]any
	if peek.IsError || json.Unmarshal([]byte(peek.Content), &rows) != nil || rows[0]["agent_id"] != first.AgentID || rows[0]["handle"] != first.Handle || rows[1]["handle"] != second.Handle {
		t.Fatalf("peek by handle = %s", peek.Content)
	}
	// Invalid multi-target calls fail before any effect.
	for _, ids := range [][]string{{first.Handle, first.AgentID}, {first.Handle, "azzzz"}, {first.Handle, "AK7M4"}, {first.Handle, " " + first.Handle}} {
		raw, _ := json.Marshal(map[string]any{"agent_ids": ids, "mode": "watch"})
		out := f.call(t, WaitAgentToolName, string(raw))
		if !out.IsError {
			t.Fatalf("wait %v accepted: %s", ids, out.Content)
		}
	}
	if watches, err := f.store.ListAgentWatches(context.Background(), f.parent); err != nil || len(watches) != 0 {
		t.Fatalf("rejected watch wrote %d watches: %v", len(watches), err)
	}
	watch := f.call(t, WaitAgentToolName, `{"agent_ids":["`+first.Handle+`"],"mode":"watch"}`)
	if watch.IsError || !strings.Contains(watch.Content, first.AgentID) || !strings.Contains(watch.Content, `"handle":"`+first.Handle+`"`) {
		t.Fatalf("watch by handle = %s", watch.Content)
	}
	if watches, _ := f.store.ListAgentWatches(context.Background(), f.parent); len(watches) != 1 || watches[0].Targets[0].ChildSessionID != first.AgentID {
		t.Fatalf("watch target = %+v", watches)
	}
	// A foreign parent cannot use the handle or the ID.
	foreign := core.ContextWithSessionID(context.Background(), "other-parent")
	for _, ref := range []string{first.Handle, first.AgentID} {
		if out := lifecycleCall(t, f.tools[CancelAgentToolName], foreign, `{"agent_id":"`+ref+`"}`); !out.IsError {
			t.Fatalf("foreign cancel %s = %s", ref, out.Content)
		}
	}
	cancelled := lifecycleResult(t, f.call(t, CancelAgentToolName, `{"agent_id":"`+first.Handle+`"}`))
	if cancelled.Status != "cancelled" || cancelled.AgentID != first.AgentID || cancelled.Handle != first.Handle {
		t.Fatalf("cancel by handle = %+v", cancelled)
	}
	collected := f.call(t, WaitAgentToolName, `{"agent_ids":["`+first.Handle+`"],"max_wait":0}`)
	if collected.IsError || !strings.Contains(collected.Content, `"handle":"`+first.Handle+`"`) {
		t.Fatalf("collect by handle = %s", collected.Content)
	}
	resumed := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+first.Handle+`","instructions":"again","label":"Fix queued steering","wait":5}`))
	if resumed.AgentID != first.AgentID || resumed.Handle != first.Handle || resumed.Label != "Fix queued steering" || resumed.RunGeneration != 2 {
		t.Fatalf("continue by handle = %+v", resumed)
	}
	if run := f.stored(t, first.AgentID); run.Handle != first.Handle || run.Label != "Fix queued steering" {
		t.Fatalf("stored after continuation = %+v", run)
	}
	close(f.runner.release)
}

func TestContinueAgentLabelValidationHasNoSideEffects(t *testing.T) {
	f := newHandleFixture(t, 1)
	child := f.spawnChild(t, "Original")
	<-f.runner.entered
	close(f.runner.release)
	if out := f.call(t, WaitAgentToolName, `{"agent_ids":["`+child.Handle+`"]}`); out.IsError {
		t.Fatal(out.Content)
	}
	before := f.stored(t, child.AgentID)
	for _, args := range []string{
		`{"agent_id":"` + child.Handle + `","instructions":"x","label":"` + strings.Repeat("y", 77) + `"}`,
		`{"agent_id":"` + child.Handle + `","instructions":"x","label":"ask @jarvis"}`,
		`{"agent_id":"` + child.Handle + `","instructions":"x","label":7}`,
		`{"agent_id":"` + child.Handle + `","instructions":"x","label":["a"]}`,
	} {
		if out := f.call(t, ContinueAgentToolName, args); !out.IsError {
			t.Fatalf("%s accepted: %s", args, out.Content)
		}
	}
	if after := f.stored(t, child.AgentID); after.RunGeneration != before.RunGeneration || after.Label != "Original" {
		t.Fatalf("invalid label changed state: %+v", after)
	}
	// Strict-null decoding keeps the label; blank clears it.
	kept := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.Handle+`","instructions":"next","label":null,"force":null,"wait":5}`))
	if kept.Label != "Original" || kept.RunGeneration != before.RunGeneration+1 {
		t.Fatalf("null label = %+v", kept)
	}
	cleared := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.Handle+`","label":"   ","wait":5}`))
	if cleared.Label != "" || f.stored(t, child.AgentID).Label != "" {
		t.Fatalf("blank label = %+v", cleared)
	}
	renamed := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.AgentID+`","label":"  Second\tpass  ","wait":5}`))
	if renamed.Label != "Second pass" {
		t.Fatalf("normalized label = %+v", renamed)
	}
	// A rejected admission preserves the old assignment.
	f.runner.admission = errors.New("session is busy")
	rejected := f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.Handle+`","instructions":"again","label":"Rejected","wait":5}`)
	if !rejected.IsError {
		t.Fatalf("admission rejection = %s", rejected.Content)
	}
	if run := f.stored(t, child.AgentID); run.Label != "Second pass" || run.Handle != child.Handle {
		t.Fatalf("rejected admission changed label: %+v", run)
	}
}

func TestContinueAgentLabelOnQueuedAndRunningChildren(t *testing.T) {
	f := newHandleFixture(t, 1)
	running := f.spawnChild(t, "Running work")
	<-f.runner.entered
	queued := f.spawnChild(t, "Queued work")
	if queued.Status != "queued" {
		t.Fatalf("second child = %+v", queued)
	}
	// Queued: a label needs instructions; instructions are undelivered and keep the label.
	if out := f.call(t, ContinueAgentToolName, `{"agent_id":"`+queued.Handle+`","label":"Renamed"}`); !out.IsError {
		t.Fatalf("queued rename accepted: %s", out.Content)
	}
	undelivered := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+queued.Handle+`","instructions":"fix it","label":"Renamed"}`))
	if undelivered.InterventionDisposition != InterventionUndelivered || undelivered.Label != "Queued work" || !strings.Contains(undelivered.Next, `"label":"Renamed"`) {
		t.Fatalf("queued labeled steer = %+v", undelivered)
	}
	if status := lifecycleResult(t, f.call(t, ContinueAgentToolName, `{"agent_id":"`+queued.Handle+`"}`)); status.Status != "queued" || status.Label != "Queued work" {
		t.Fatalf("queued status = %+v", status)
	}
	// Running: label without instructions is an error; deferred consumption applies later.
	if out := f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","label":"Renamed","instructions":"  "}`); !out.IsError {
		t.Fatalf("running rename accepted: %s", out.Content)
	}
	var receipt map[string]any
	out := f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","instructions":"focus","label":"Fix queued steering"}`)
	if out.IsError || json.Unmarshal([]byte(out.Content), &receipt) != nil {
		t.Fatal(out.Content)
	}
	if receipt["intervention_disposition"] != InterventionQueued || receipt["label"] != "Running work" || receipt["pending_label"] != "Fix queued steering" || receipt["handle"] != running.Handle || receipt["agent_id"] != running.AgentID {
		t.Fatalf("queued steering receipt = %v", receipt)
	}
	if run := f.stored(t, running.AgentID); run.Label != "Running work" {
		t.Fatalf("label applied before consumption: %+v", run)
	}
	commit := f.runner.lastAck()
	commit()
	commit() // exactly once
	if run := f.stored(t, running.AgentID); run.Label != "Fix queued steering" {
		t.Fatalf("label after consumption = %+v", run)
	}
	if out := f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`"}`); !out.IsError {
		t.Fatalf("running status-only continue = %s", out.Content)
	}
	// Unlabeled steering never clears the assignment.
	f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","instructions":"more"}`)
	if run := f.stored(t, running.AgentID); run.Label != "Fix queued steering" {
		t.Fatalf("unlabeled steer changed label: %+v", run)
	}
	// Immediate consumption is reported truthfully.
	f.runner.immediate = true
	receipt = nil
	if err := json.Unmarshal([]byte(f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","instructions":"now","label":""}`).Content), &receipt); err != nil {
		t.Fatal(err)
	}
	if receipt["intervention_disposition"] != InterventionConsumed || receipt["label"] != nil || receipt["pending_label"] != nil {
		t.Fatalf("immediate steering receipt = %v", receipt)
	}
	f.runner.immediate = false
	// A stale acknowledgement cannot relabel a later generation.
	f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","instructions":"late","label":"Stale"}`)
	stale := f.runner.lastAck()
	f.call(t, CancelAgentToolName, `{"agent_id":"`+running.Handle+`"}`)
	f.call(t, ContinueAgentToolName, `{"agent_id":"`+running.Handle+`","label":"Current","wait":0}`)
	stale()
	if run := f.stored(t, running.AgentID); run.Label != "Current" {
		t.Fatalf("stale acknowledgement relabeled: %+v", run)
	}
	close(f.runner.release)
}

func TestLabeledSteeringRequiresAcknowledgingHost(t *testing.T) {
	runner := &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}
	spawn := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	spawn.SetRunner(runner)
	ctx := core.ContextWithSessionID(context.Background(), "plain-parent")
	child := lifecycleResult(t, lifecycleCall(t, spawn, ctx, `{"agent_name":"developer","prompt":"work","label":"Old","wait":0}`))
	<-runner.entered
	steer := &agentControlTool{name: ContinueAgentToolName, spawn: spawn}
	out := lifecycleCall(t, steer, ctx, `{"agent_id":"`+child.AgentID+`","instructions":"focus","label":"New"}`)
	runner.mu.Lock()
	steered := runner.steered
	runner.mu.Unlock()
	if !out.IsError || steered != "" {
		t.Fatalf("unacknowledged labeled steer = %s (steered %q)", out.Content, steered)
	}
	if child.Handle != "" {
		t.Fatalf("storeless run minted handle %q", child.Handle)
	}
	if out := lifecycleCall(t, steer, ctx, `{"agent_id":"`+child.AgentID+`","instructions":"focus"}`); out.IsError {
		t.Fatalf("unlabeled steering regressed: %s", out.Content)
	}
	close(runner.release)
	_ = spawn.Shutdown(context.Background())
}

func TestCodeModeAddressesChildrenByHandle(t *testing.T) {
	f := newHandleFixture(t, 2)
	close(f.runner.release)
	cfg := DefaultToolConfig()
	cfg.Enabled = []string{CodeModeToolName, SpawnAgentToolName}
	manager, err := NewToolManager(&cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(manager.ApprovalMgr.Close)
	manager.GetSpawnAgentTool().SetRunner(f.runner)
	h := testutil.NewEngineHarness()
	t.Cleanup(h.Engine.CloseCodeMode)
	manager.Registry.RegisterWithEngine(h.Engine)
	code := `
const spawned = await tools.spawn_agent({agent_name:'developer',prompt:'smoke',label:'Smoke test',wait:0});
if (spawned.isError) throw Error(spawned.text);
const child = JSON.parse(spawned.text);
if (!/^a[0-9a-hjkmnp-tv-z]{4}$/.test(child.handle) || child.agent_id === child.handle) throw Error(spawned.text);
const done = await tools.wait_agent({agent_ids:[child.handle],mode:null,return_when:null,max_wait:5,fail_fast:null,note:null});
if (done.isError) throw Error(done.text);
const dup = await tools.wait_agent({agent_ids:[child.handle, child.agent_id],mode:'peek'});
if (!dup.isError) throw Error('duplicate accepted: ' + dup.text);
const next = await tools.continue_agent({agent_id:child.handle,instructions:'again',label:null,force:null,wait:5});
if (next.isError) throw Error(next.text);
text(next.text);
`
	h.Provider.AddToolCall("compose", CodeModeToolName, map[string]any{"code": code}).AddTextResponse("done")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if _, err := h.Run(core.ContextWithSessionID(ctx, f.parent), core.Request{SessionID: f.parent, Messages: []core.Message{core.UserText("go")}, Tools: manager.GetSpecs(), MaxTurns: 3}); err != nil {
		t.Fatal(err)
	}
	for _, request := range h.Provider.RecordedRequests() {
		for _, message := range request.Messages {
			for _, part := range message.Parts {
				if result := part.ToolResult; result != nil && result.ID == "compose" {
					content := core.ToolResultTextContent(result)
					if result.IsError || !strings.Contains(content, `"label":"Smoke test"`) || !strings.Contains(content, `"run_generation":2`) {
						t.Fatalf("code mode result = %s", content)
					}
					return
				}
			}
		}
	}
	t.Fatal("provider did not receive script result")
}

func TestAgentControlPreviewsNeverPrintReferences(t *testing.T) {
	tool := func(name string) *agentControlTool { return &agentControlTool{name: name} }
	for _, tc := range []struct{ name, args, want string }{
		{WaitAgentToolName, `{"agent_ids":["ak7m4"]}`, "1 subagent"},
		{WaitAgentToolName, `{"agent_ids":["ak7m4","20261219-164240-9f9e8d7c"],"mode":"watch"}`, "watch: 2 subagents"},
		{ContinueAgentToolName, `{"agent_id":"ak7m4","instructions":"go"}`, "subagent"},
		{CancelAgentToolName, `{"agent_id":"20261219-164240-9f9e8d7c"}`, "subagent"},
		{ListAgentsToolName, `{"status":"running"}`, "running"},
	} {
		if got := tool(tc.name).Preview(json.RawMessage(tc.args)); got != tc.want {
			t.Errorf("%s preview = %q, want %q", tc.name, got, tc.want)
		}
	}
}
