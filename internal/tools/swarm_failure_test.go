package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const oneSwarmMember = `{"agents":[{"agent":"developer","prompt":"work"}]}`

func TestRunSwarmPreflightVetoesEntireRoster(t *testing.T) {
	for _, tc := range []struct {
		name, last, want string
	}{
		{"unknown agent", `{"agent":"unknown","prompt":"last"}`, "agent unavailable in host"},
		{"unsupported model", `{"agent":"developer","prompt":"last","model":"debug:unavailable"}`, "model unavailable in host"},
		{"malformed model", `{"agent":"developer","prompt":"last","model":"unqualified"}`, "provider:model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runner := &swarmTestRunner{check: func(_ context.Context, agent, model string, _ []string) error {
				switch {
				case agent == "unknown":
					return errors.New("agent unavailable in host")
				case model == "debug:unavailable":
					return errors.New("model unavailable in host")
				default:
					return nil
				}
			}}
			spawn := swarmTestTool(runner, 2)
			ctx := core.ContextWithSessionID(context.Background(), session.NewID())
			args := json.RawMessage(`{"agents":[{"agent":"developer","prompt":"first"},` + tc.last + `]}`)
			out, err := spawn.RunSwarm(ctx, args, nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) || len(out.Programmatic) != 0 {
				t.Fatalf("RunSwarm returned receipt %s, error %v; want rejection %q", out.Programmatic, err, tc.want)
			}
			assertNoSwarmLaunch(t, spawn, runner)
		})
	}
}

func TestRunSwarmRejectsRestrictedCaller(t *testing.T) {
	for _, restriction := range []string{"lifecycle reserve", "depth exhausted", "already cancelled"} {
		t.Run(restriction, func(t *testing.T) {
			runner := &swarmTestRunner{}
			spawn := swarmTestTool(runner, 1)
			ctx := core.ContextWithSessionID(context.Background(), session.NewID())
			switch restriction {
			case "lifecycle reserve":
				ctx = ContextWithAgentLifecycleRestricted(ctx)
			case "depth exhausted":
				spawn.SetRemainingDepth(0)
				if spawn.SwarmAvailable(t.Context()) {
					t.Error("depth-exhausted spawn tool advertises swarm")
				}
			case "already cancelled":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			out, err := spawn.RunSwarm(ctx, json.RawMessage(oneSwarmMember), nil)
			if err == nil || len(out.Programmatic) != 0 {
				t.Fatalf("RunSwarm returned receipt %s, error %v; want rejection", out.Programmatic, err)
			}
			assertNoSwarmLaunch(t, spawn, runner)
		})
	}
}

func assertNoSwarmLaunch(t *testing.T, spawn *SpawnAgentTool, runner *swarmTestRunner) {
	t.Helper()
	spawn.manager.mu.Lock()
	registered := len(spawn.manager.agents)
	spawn.manager.mu.Unlock()
	if starts := runner.starts.Load(); starts != 0 || registered != 0 {
		t.Fatalf("started %d and registered %d children before rejection", starts, registered)
	}
}

func TestRunSwarmCancellationDrainsOnlyItsOwnChildren(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent := core.ContextWithSessionID(context.Background(), session.NewID())
		ctx, cancel := context.WithCancel(parent)
		ordinaryRelease, swarmRelease := make(chan struct{}), make(chan struct{})
		releaseOrdinary := sync.OnceFunc(func() { close(ordinaryRelease) })
		releaseSwarm := sync.OnceFunc(func() { close(swarmRelease) })
		stopped := make(chan struct{}, 4)
		runner := &swarmTestRunner{run: func(ctx context.Context, _, prompt string, _ int, _ string, _ SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
			if prompt == "ordinary" {
				select {
				case <-ordinaryRelease:
					return SpawnAgentRunResult{SessionID: opts.ChildSessionID, Output: "ordinary finished"}, ctx.Err()
				case <-ctx.Done():
					return SpawnAgentRunResult{}, ctx.Err()
				}
			}
			select {
			case <-ctx.Done():
				stopped <- struct{}{}
				<-swarmRelease // Simulate cleanup after cancellation, holding the native slot.
			case <-swarmRelease:
			}
			return SpawnAgentRunResult{}, ctx.Err()
		}}
		spawn := swarmTestTool(runner, 2)
		defer func() {
			cancel()
			releaseSwarm()
			releaseOrdinary()
			synctest.Wait()
			spawn.manager.mu.Lock()
			defer spawn.manager.mu.Unlock()
			for id := range spawn.manager.agents {
				processAgentEntries.Delete(id)
			}
		}()

		ordinary := lifecycleResult(t, lifecycleCall(t, spawn, parent, `{"agent_name":"developer","prompt":"ordinary","wait":0}`))
		synctest.Wait() // Leave the ordinary child occupying one of the two slots.
		var staged atomic.Int32
		done := make(chan error, 1)
		go func() {
			_, err := spawn.RunSwarm(ctx, json.RawMessage(`{"concurrency":3,"agents":[{"agent":"developer","prompt":"swarm","count":4}]}`), func(func() error) { staged.Add(1) })
			done <- err
		}()
		synctest.Wait()
		if starts := runner.starts.Load(); starts != 2 || countQueuedSwarmChildren(spawn) != 2 {
			t.Fatalf("wanted ordinary and one swarm runner started plus two queued swarm children; got %d starts and %d queued", starts, countQueuedSwarmChildren(spawn))
		}

		cancel()
		synctest.Wait()
		select {
		case <-stopped:
		default:
			t.Fatal("the running swarm child did not observe cancellation")
		}
		select {
		case <-done:
			t.Fatal("swarm returned before the running child exited")
		default:
		}
		if queued := countQueuedSwarmChildren(spawn); queued != 0 {
			t.Fatalf("%d queued swarm children remained blocked on slots after cancellation", queued)
		}
		releaseSwarm()
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("RunSwarm error = %v, want context.Canceled", err)
			}
		default:
			t.Fatal("swarm did not return after its children exited")
		}
		if runner.starts.Load() != 2 || staged.Load() != 0 {
			t.Fatalf("after cancellation: %d total starts and %d staged collections, want 2 and 0", runner.starts.Load(), staged.Load())
		}

		releaseOrdinary()
		synctest.Wait()
		waited := waitForSwarmTestChild(t, spawn, parent, ordinary.AgentID)
		if waited.Status != "completed" || waited.Output != "ordinary finished" {
			t.Fatalf("ordinary child affected by swarm cancellation: %+v", waited)
		}
	})
}

func countQueuedSwarmChildren(spawn *SpawnAgentTool) int {
	spawn.manager.mu.Lock()
	defer spawn.manager.mu.Unlock()
	var queued int
	for _, entry := range spawn.manager.agents {
		if entry.record.Status == "queued" {
			queued++
		}
	}
	return queued
}

func TestRunSwarmOversizedResultRemainsCollectable(t *testing.T) {
	text := strings.Repeat("long result\n", 256)
	runner := &swarmTestRunner{run: func(_ context.Context, _, _ string, _ int, _ string, _ SubagentEventCallback, opts SpawnAgentRunOptions) (SpawnAgentRunResult, error) {
		return SpawnAgentRunResult{SessionID: opts.ChildSessionID, Output: text}, nil
	}}
	spawn := swarmTestTool(runner, 1)
	ctx := core.ContextWithSessionID(context.Background(), session.NewID())
	var staged atomic.Int32
	out, err := spawn.RunSwarm(ctx, json.RawMessage(oneSwarmMember), func(func() error) { staged.Add(1) })
	must.NoErr(t, err)
	var receipt struct {
		Members []swarm.Result `json:"members"`
	}
	must.NoErr(t, json.Unmarshal(out.Programmatic, &receipt))
	if len(receipt.Members) != 1 {
		t.Fatalf("receipt members = %d, want 1", len(receipt.Members))
	}
	member := receipt.Members[0]
	if member.AgentID == "" || member.Status != "completed" || !member.ResultPending || member.Output != "" {
		t.Fatalf("oversized result was not deferred: %+v", member)
	}
	defer processAgentEntries.Delete(member.AgentID)
	if got := staged.Load(); got != 0 {
		t.Fatalf("staged %d collections for an undelivered result", got)
	}
	waited := waitForSwarmTestChild(t, spawn, ctx, member.AgentID)
	if waited.Status != "completed" || waited.Output != text {
		t.Fatalf("native wait returned status %q and %d output bytes; want completed and %d bytes", waited.Status, len(waited.Output), len(text))
	}
}

func waitForSwarmTestChild(t *testing.T, spawn *SpawnAgentTool, ctx context.Context, agentID string) SpawnAgentResult {
	t.Helper()
	wait := &agentControlTool{name: WaitAgentToolName, spawn: spawn}
	out := lifecycleCall(t, wait, ctx, `{"agent_ids":["`+agentID+`"],"max_wait":0}`)
	var results []SpawnAgentResult
	must.NoErr(t, json.Unmarshal([]byte(out.Content), &results))
	if len(results) != 1 || results[0].AgentID != agentID || agentID == "" {
		t.Fatalf("wait_agent for %q returned %s", agentID, out.Content)
	}
	return results[0]
}

func TestRunSwarmPreflightsConfiguredModel(t *testing.T) {
	runner := &swarmTestRunner{check: func(_ context.Context, _, model string, _ []string) error {
		if model != "configured" {
			t.Fatalf("preflight model=%q", model)
		}
		return errors.New("disallowed model")
	}}
	spawn := swarmTestTool(runner, 1)
	spawn.config.AgentModels = map[string]string{"developer": "configured"}
	if _, err := spawn.RunSwarm(t.Context(), json.RawMessage(oneSwarmMember), nil); err == nil || !strings.Contains(err.Error(), "disallowed model") {
		t.Fatalf("unexpected error: %v", err)
	}
	assertNoSwarmLaunch(t, spawn, runner)
}
