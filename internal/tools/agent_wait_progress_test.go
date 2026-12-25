package tools

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type progressWaitStart struct {
	callID string
	cb     SubagentEventCallback
}

type progressWaitRunner struct {
	started chan progressWaitStart
	emit    chan struct{}
	release chan struct{}
}

func (r *progressWaitRunner) RunAgent(ctx context.Context, agentName, prompt string, depth int) (SpawnAgentRunResult, error) {
	return r.RunAgentWithCallback(ctx, agentName, prompt, depth, "", nil)
}

func (r *progressWaitRunner) RunAgentWithCallback(ctx context.Context, agentName, prompt string, depth int, callID string, cb SubagentEventCallback) (SpawnAgentRunResult, error) {
	return r.RunAgentWithCallbackAndOptions(ctx, agentName, prompt, depth, callID, cb, SpawnAgentRunOptions{})
}

func (r *progressWaitRunner) RunAgentWithCallbackAndOptions(_ context.Context, _, _ string, _ int, callID string, cb SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
	r.started <- progressWaitStart{callID: callID, cb: cb}
	<-r.emit
	cb(callID, SubagentEvent{Type: SubagentEventToolStart, ToolName: "echo"})
	<-r.release
	return SpawnAgentRunResult{Output: "done", SessionID: opts.ChildSessionID}, nil
}

func TestWaitAgentAllForwardsProgressWhileBlocked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		runner := &progressWaitRunner{
			started: make(chan progressWaitStart),
			emit:    make(chan struct{}),
			release: make(chan struct{}),
		}
		released := false
		defer func() {
			if !released {
				close(runner.release)
			}
		}()
		spawn := NewSpawnAgentTool(SpawnConfig{MaxParallel: 2, MaxDepth: 2}, 0)
		spawn.SetRunner(runner)
		parentCtx := core.ContextWithSessionID(context.Background(), "wait-progress-parent")
		spawned := lifecycleResult(t, lifecycleCall(t, spawn, core.ContextWithCallID(parentCtx, "spawn-call"), `{"agent_name":"developer","prompt":"work","wait":0}`))
		start := <-runner.started
		if start.callID != "spawn-call" {
			t.Fatalf("child spawn call id = %q, want spawn-call", start.callID)
		}

		type progressEvent struct {
			callID string
			event  SubagentEvent
		}
		received := make(chan progressEvent, 1)
		waitCtx := ContextWithSubagentEventCallback(core.ContextWithCallID(parentCtx, "wait-call"), func(callID string, event SubagentEvent) {
			received <- progressEvent{callID: callID, event: event}
		})
		wait := &agentControlTool{name: WaitAgentToolName, spawn: spawn}
		waitArgs, err := json.Marshal(map[string]any{"agent_ids": []string{spawned.AgentID}, "max_wait": 30})
		must.NoErr(t, err)
		type waitResult struct {
			out core.ToolOutput
			err error
		}
		waitDone := make(chan waitResult, 1)
		go func() {
			out, err := wait.Execute(waitCtx, waitArgs)
			waitDone <- waitResult{out: out, err: err}
		}()
		// The default all-mode wait is now attached and blocked on the child.
		synctest.Wait()
		runner.emit <- struct{}{}
		var got progressEvent
		select {
		case got = <-received:
		case <-time.After(time.Second):
			t.Fatal("wait_agent all did not forward child progress while blocked")
		}
		if got.callID != "wait-call" || got.event.Type != SubagentEventToolStart || got.event.ToolName != "echo" {
			t.Fatalf("forwarded progress = %+v", got)
		}
		select {
		case result := <-waitDone:
			t.Fatalf("wait_agent returned before child released: %+v", result)
		default:
		}
		close(runner.release)
		released = true
		result := <-waitDone
		must.NoErr(t, result.err)
		var results []SpawnAgentResult
		if err := json.Unmarshal([]byte(result.out.Content), &results); err != nil || len(results) != 1 || results[0].Status != "completed" || results[0].Output != "done" {
			t.Fatalf("wait_agent all result = %s err=%v", result.out.Content, err)
		}
	})
}

// A quiet provider is still running. A parent can inspect it without collecting,
// restarting it, or relying on the child emitting visible text.
func TestWaitAgentReportsLiveActivity(t *testing.T) {
	runner := &activityRunner{lifecycleRunner: &lifecycleRunner{entered: make(chan string, 1), release: make(chan struct{})}}
	spawn := NewSpawnAgentTool(SpawnConfig{MaxParallel: 1, MaxDepth: 2}, 0)
	spawn.SetRunner(runner)
	ctx := core.ContextWithSessionID(t.Context(), session.NewID())
	child := lifecycleResult(t, lifecycleCall(t, spawn, ctx, `{"agent_name":"developer","prompt":"work","wait":0}`))
	<-runner.entered
	release := sync.OnceFunc(func() { close(runner.release) })
	defer release()
	read := func(name, args string) SpawnAgentResult {
		t.Helper()
		out := lifecycleCall(t, &agentControlTool{name: name, spawn: spawn}, ctx, args)
		var rows []SpawnAgentResult
		must.NoErr(t, json.Unmarshal([]byte(out.Content), &rows))
		if len(rows) != 1 {
			t.Fatal(out.Content)
		}
		return rows[0]
	}
	ids := `{"agent_ids":["` + child.AgentID + `"]`
	for _, row := range []SpawnAgentResult{
		read(ListAgentsToolName, `{}`),
		read(WaitAgentToolName, ids+`,"mode":"peek"}`),
		read(WaitAgentToolName, ids+`,"max_wait":0}`),
	} {
		if row.ProviderActivity != "quiet" || row.Status != "running" || row.AgentID != child.AgentID || time.Since(row.LastActivity) < 5*time.Minute {
			t.Fatalf("live receipt: %+v", row)
		}
	}
	release()
	if final := read(WaitAgentToolName, ids+`}`); final.ProviderActivity != "" || final.Status != "completed" || final.Output != "done" {
		t.Fatalf("final receipt: %+v", final)
	}
}

type activityRunner struct{ *lifecycleRunner }

func (r *activityRunner) RunAgentWithCallbackAndOptions(ctx context.Context, name, prompt string, depth int, id string, cb SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
	ctx = core.ContextWithSessionID(ctx, opts.ChildSessionID)
	defer stream.TrackActivity(ctx, func() (string, time.Time) { return "quiet", time.Now().Add(-5 * time.Minute) })()
	return r.lifecycleRunner.RunAgentWithCallbackAndOptions(ctx, name, prompt, depth, id, cb, opts)
}
