package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type swarmTestRunner struct {
	run    func(context.Context, string, string, int, string, SubagentEventCallback, SpawnAgentRunOptions) (SpawnAgentRunResult, error)
	check  func(context.Context, string, string, []string) error
	starts atomic.Int32
}

func (r *swarmTestRunner) CheckSwarmAgent(ctx context.Context, agent, model string, tools []string) error {
	if r.check != nil {
		return r.check(ctx, agent, model, tools)
	}
	return nil
}

func (r *swarmTestRunner) RunAgent(ctx context.Context, agent, prompt string, depth int) (SpawnAgentRunResult, error) {
	return r.RunAgentWithOptions(ctx, agent, prompt, depth, SpawnAgentRunOptions{})
}

func (r *swarmTestRunner) RunAgentWithOptions(ctx context.Context, agent, prompt string, depth int, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
	return r.RunAgentWithCallbackAndOptions(ctx, agent, prompt, depth, "", nil, opts)
}

func (r *swarmTestRunner) RunAgentWithCallback(ctx context.Context, agent, prompt string, depth int, id string, cb SubagentEventCallback) (SpawnAgentRunResult, error) {
	return r.RunAgentWithCallbackAndOptions(ctx, agent, prompt, depth, id, cb, SpawnAgentRunOptions{})
}

func (r *swarmTestRunner) RunAgentWithCallbackAndOptions(ctx context.Context, agent, prompt string, depth int, id string, cb SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
	r.starts.Add(1)
	if r.run != nil {
		return r.run(ctx, agent, prompt, depth, id, cb, opts)
	}
	return SpawnAgentRunResult{Output: prompt, SessionID: opts.ChildSessionID}, nil
}

func swarmTestTool(r *swarmTestRunner, parallel int) *SpawnAgentTool {
	cfg := DefaultSpawnConfig()
	cfg.MaxParallel = parallel
	tool := NewSpawnAgentTool(cfg, 0)
	tool.SetRunner(r)
	return tool
}

const swarmOrderedTestMembers = 20

type swarmOrderedTestChild struct {
	prompt, callID, sessionID string
}

func TestRunSwarmOrderedNativeReceiptAndStagedCollection(t *testing.T) {
	const parent = "swarm-ordered-receipt-parent"
	ctx, cancel := context.WithTimeout(core.ContextWithSessionID(t.Context(), parent), 10*time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()

	entered := make(chan swarmOrderedTestChild, swarmOrderedTestMembers)
	ready := make(chan struct{})
	var arrived atomic.Int32
	runner := &swarmTestRunner{run: func(childCtx context.Context, agent, prompt string, depth int, callID string, cb SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
		entered <- swarmOrderedTestChild{prompt: prompt, callID: callID, sessionID: opts.ChildSessionID}
		if arrived.Add(1) == swarmOrderedTestMembers {
			close(ready)
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return SpawnAgentRunResult{}, ctx.Err()
		}
		scoped, stop := context.WithDeadline(childCtx, deadline)
		defer stop()
		return runSwarmOrderedTestChild(scoped, agent, prompt, depth, callID, cb, opts)
	}}
	tool := swarmTestTool(runner, swarmOrderedTestMembers)
	if !tool.SwarmAvailable(t.Context()) {
		t.Fatal("native runner should support swarm")
	}

	assignments := make([]swarm.Assignment, 0, swarmOrderedTestMembers)
	for i := 1; i <= swarmOrderedTestMembers; i++ {
		assignments = append(assignments, swarm.Assignment{Agent: "developer", Prompt: fmt.Sprintf("task %02d", i)})
	}
	raw, err := json.Marshal(map[string]any{"agents": assignments, "concurrency": swarmOrderedTestMembers, "max_turns": 3})
	must.NoErr(t, err)
	var mu sync.Mutex
	var staged []func() error
	out, err := tool.RunSwarm(ctx, raw, func(commit func() error) {
		mu.Lock()
		staged = append(staged, commit)
		mu.Unlock()
	})
	must.NoErr(t, err)
	if out.IsError || runner.starts.Load() != swarmOrderedTestMembers {
		t.Fatalf("swarm failed or did not launch all children: starts=%d output=%+v", runner.starts.Load(), out)
	}

	close(entered)
	children := make(map[string]swarmOrderedTestChild, swarmOrderedTestMembers)
	calls := make(map[string]bool, swarmOrderedTestMembers)
	for child := range entered {
		if child.callID == "" || calls[child.callID] {
			t.Fatalf("missing or duplicate native call ID: %+v", child)
		}
		calls[child.callID] = true
		children[child.prompt] = child
	}
	ids := assertSwarmOrderedTestReceipt(t, ctx, tool, out, children, parent)
	for _, commit := range staged {
		must.NoErr(t, commit())
	}
	for _, id := range ids {
		record, _, err := tool.manager.get(ctx, id, parent)
		must.NoErr(t, err)
		if record.CollectedAt.IsZero() {
			t.Fatalf("successful child %s was not collected on commit", id)
		}
	}
}

func runSwarmOrderedTestChild(ctx context.Context, agent, prompt string, depth int, callID string, cb SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
	if agent != "developer" || depth != 1 || opts.RemainingDepth == nil || *opts.RemainingDepth != 0 || opts.Swarm == nil || opts.Swarm.MaxTurns != 3 {
		return SpawnAgentRunResult{}, fmt.Errorf("unexpected agent, depth, or swarm options: agent=%s depth=%d opts=%+v", agent, depth, opts)
	}
	memberID := "w" + strings.TrimPrefix(prompt, "task ")
	if !strings.Contains(opts.Swarm.SystemSuffix, memberID) {
		return SpawnAgentRunResult{}, fmt.Errorf("suffix does not identify %s: %q", memberID, opts.Swarm.SystemSuffix)
	}
	cb(callID, SubagentEvent{Type: SubagentEventInit, Provider: "test-provider", Model: "test-model"})
	cb(callID, SubagentEvent{Type: SubagentEventUsage, CountsTurn: true})

	switch memberID {
	case "w01":
		// The native child cannot finish before the host has seen w02 exit.
		// An implementation returning results in completion order will fail.
		if err := awaitSwarmOrderedTestPost(ctx, opts.Swarm.HostTools); err != nil {
			return SpawnAgentRunResult{}, err
		}
	case "w02":
		if _, err := invokeSwarmTestBoard(ctx, opts.Swarm.HostTools, "board_post", `{"message":"handoff from second"}`); err != nil {
			return SpawnAgentRunResult{}, err
		}
	case "w20":
		return SpawnAgentRunResult{SessionID: opts.ChildSessionID}, errors.New("member task failed")
	}
	return SpawnAgentRunResult{Output: "answer for " + prompt, SessionID: opts.ChildSessionID}, nil
}

func awaitSwarmOrderedTestPost(ctx context.Context, tools []core.Tool) error {
	var handedOff, exited bool
	for !exited {
		content, err := invokeSwarmTestBoard(ctx, tools, "board_read", `{"wait_ms":1000}`)
		if err != nil {
			return err
		}
		var page swarm.Page
		if err := json.Unmarshal([]byte(content), &page); err != nil {
			return err
		}
		for _, post := range page.Posts {
			handedOff = handedOff || (post.From == "w02" && post.Message == "handoff from second")
			exited = exited || (post.From == "system" && strings.Contains(post.Message, "w02 exited"))
		}
	}
	if !handedOff {
		return errors.New("board did not deliver w02's handoff before its exit")
	}
	return nil
}

func invokeSwarmTestBoard(ctx context.Context, tools []core.Tool, name, args string) (string, error) {
	for _, tool := range tools {
		if tool.Spec().Name == name {
			out, err := tool.Execute(ctx, json.RawMessage(args))
			if out.IsError && err == nil {
				err = fmt.Errorf("%s: %s", name, out.Content)
			}
			return out.Content, err
		}
	}
	return "", fmt.Errorf("missing host tool %s", name)
}

func assertSwarmOrderedTestReceipt(t *testing.T, ctx context.Context, tool *SpawnAgentTool, out core.ToolOutput, children map[string]swarmOrderedTestChild, parent string) []string {
	t.Helper()
	var receipt struct {
		ID      string         `json:"id"`
		Status  string         `json:"status"`
		Counts  map[string]int `json:"counts"`
		Members []swarm.Result `json:"members"`
	}
	must.NoErr(t, json.Unmarshal(out.Programmatic, &receipt))
	if receipt.ID == "" || receipt.Status != "partial" || len(receipt.Members) != swarmOrderedTestMembers || receipt.Counts["total"] != swarmOrderedTestMembers || receipt.Counts["completed"] != swarmOrderedTestMembers-1 || receipt.Counts["failed"] != 1 {
		t.Fatalf("unexpected swarm receipt: %s", out.Programmatic)
	}

	seen := make(map[string]bool, swarmOrderedTestMembers)
	var successful []string
	for i, member := range receipt.Members {
		prompt := fmt.Sprintf("task %02d", i+1)
		if member.ID != fmt.Sprintf("w%02d", i+1) || member.Agent != "developer" || member.AgentID == "" || seen[member.AgentID] || member.AgentID != children[prompt].sessionID {
			t.Fatalf("invalid ordered native identity for %s: %+v", prompt, member)
		}
		seen[member.AgentID] = true
		record, _, err := tool.manager.get(ctx, member.AgentID, parent)
		must.NoErr(t, err)
		if record.ParentSessionID != parent || record.TurnsGranted != 3 || record.TurnsUsed != 1 || !record.CollectedAt.IsZero() || record.Status != member.Status {
			t.Fatalf("unexpected native record before committing staged collection: %+v", record)
		}
		if i == swarmOrderedTestMembers-1 {
			if member.Status != "failed" || !strings.Contains(member.Error, "member task failed") {
				t.Fatalf("failed member lost its failure: %+v", member)
			}
			continue
		}
		if member.Status != "completed" || member.Output != "answer for "+prompt || member.Error != "" || member.ResultPending || member.Provider != "test-provider" || member.Model != "test-model" {
			t.Fatalf("unexpected completed member: %+v", member)
		}
		successful = append(successful, member.AgentID)
	}
	return successful
}

func TestRunSwarmSharesOrdinaryAgentSlots(t *testing.T) {
	ctx, cancel := context.WithTimeout(core.ContextWithSessionID(t.Context(), "swarm-shared-slots-parent"), 10*time.Second)
	defer cancel()
	ordinaryEntered, ordinaryRelease := make(chan struct{}), make(chan struct{})
	swarmEntered, swarmRelease := make(chan struct{}, 3), make(chan struct{})
	runner := &swarmTestRunner{run: func(_ context.Context, _, prompt string, _ int, _ string, _ SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
		var release <-chan struct{}
		if prompt == "ordinary" {
			if opts.Swarm != nil {
				return SpawnAgentRunResult{}, errors.New("ordinary child inherited swarm options")
			}
			close(ordinaryEntered)
			release = ordinaryRelease
		} else {
			swarmEntered <- struct{}{}
			release = swarmRelease
		}
		select {
		case <-release:
			return SpawnAgentRunResult{Output: prompt, SessionID: opts.ChildSessionID}, nil
		case <-ctx.Done():
			return SpawnAgentRunResult{}, ctx.Err()
		}
	}}
	tool := swarmTestTool(runner, 2)
	ordinary := lifecycleResult(t, lifecycleCall(t, tool, ctx, `{"agent_name":"developer","prompt":"ordinary","wait":0}`))
	if ordinary.AgentID == "" {
		t.Fatalf("ordinary child did not start: %+v", ordinary)
	}
	awaitSwarmTestSignal(t, ctx, ordinaryEntered, "ordinary child")

	done := make(chan error, 1)
	go func() {
		_, err := tool.RunSwarm(ctx, json.RawMessage(`{"agents":[{"agent":"developer","prompt":"swarm task","count":3}],"concurrency":3,"tools":[]}`), func(func() error) {})
		done <- err
	}()
	awaitSwarmTestSignal(t, ctx, swarmEntered, "first swarm child")
	if got := len(tool.manager.slots); got != 2 {
		t.Fatalf("ordinary and swarm children do not share native slots: occupied=%d, want 2", got)
	}
	if got := runner.starts.Load(); got != 2 {
		t.Fatalf("swarm bypassed the inherited concurrency limit: starts=%d, want 2", got)
	}

	close(ordinaryRelease)
	awaitSwarmTestSignal(t, ctx, swarmEntered, "swarm child taking the ordinary child's slot")
	if got := runner.starts.Load(); got != 3 {
		t.Fatalf("swarm filled more than one newly available slot: starts=%d, want 3", got)
	}
	close(swarmRelease)
	select {
	case err := <-done:
		must.NoErr(t, err)
	case <-ctx.Done():
		t.Fatal("swarm did not finish after releasing all slots")
	}
	if got := runner.starts.Load(); got != 4 {
		t.Fatalf("not all children ran: starts=%d, want 4", got)
	}
}

func awaitSwarmTestSignal(t *testing.T, ctx context.Context, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s: %v", what, ctx.Err())
	}
}
