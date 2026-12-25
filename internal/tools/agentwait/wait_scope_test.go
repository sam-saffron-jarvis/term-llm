package agentwait

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

type scopedAttachHost struct {
	events []string
}

func (h *scopedAttachHost) Snapshot(_ context.Context, _ string, ids []string) []State {
	states := make([]State, 0, len(ids))
	for _, id := range ids {
		states = append(states, State{ID: id, Record: session.AgentRun{ID: id, Status: "running"}, Handle: id})
	}
	return states
}

func (h *scopedAttachHost) Attach(handle any) any {
	h.events = append(h.events, "attach:"+handle.(string))
	return "token:" + handle.(string)
}

func (h *scopedAttachHost) Detach(handle any, token any) {
	h.events = append(h.events, "detach:"+handle.(string))
}

func (h *scopedAttachHost) Wait(_ context.Context, handle any, _ time.Duration) bool {
	h.events = append(h.events, "wait:"+handle.(string))
	return false
}

func (h *scopedAttachHost) Deliver(_ context.Context, record session.AgentRun, _ any) core.ToolOutput {
	return core.TextOutput("{}")
}

func (h *scopedAttachHost) Status(_ context.Context, _ session.AgentRun) string {
	return "{}"
}

func (h *scopedAttachHost) Watch(context.Context, string, WaitArgs) (agentwake.Registration, error) {
	return agentwake.Registration{}, errors.New("watch unsupported")
}

func TestWaitAllScopesAttachmentToEachSiblingWait(t *testing.T) {
	host := &scopedAttachHost{}
	must.NoErr(t, must.ErrOf(Wait(context.Background(), "parent", WaitArgs{AgentIDs: []string{"a", "b"}, MaxWait: new(30)}, host)))
	if got := strings.Join(host.events, ","); got != "attach:a,wait:a,detach:a,attach:b,wait:b,detach:b" {
		t.Fatalf("attach lifecycle = %q", got)
	}
}

type failFastHost struct {
	scopedAttachHost
	done  chan struct{}
	slow  chan struct{}
	ready chan struct{}
}

func (h *failFastHost) Snapshot(ctx context.Context, parent string, ids []string) []State {
	states := h.scopedAttachHost.Snapshot(ctx, parent, ids)
	for i := range states {
		state := &states[i]
		state.Done = h.slow
		if state.ID == "failure" {
			state.Done = h.done
			select {
			case <-h.done:
				state.Record.Status = "failed"
			default:
			}
		}
	}
	return states
}

func (h *failFastHost) Attach(handle any) any {
	if handle == "failure" {
		close(h.ready)
	}
	return h.scopedAttachHost.Attach(handle)
}

func TestWaitAgentFailFastDoesNotWaitBehindSlowSibling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &failFastHost{done: make(chan struct{}), slow: make(chan struct{}), ready: make(chan struct{})}
		go func() {
			<-host.ready
			close(host.done)
		}()
		var observed []session.AgentRun
		ctx := WithObserver(t.Context(), func(run session.AgentRun) { observed = append(observed, run) })
		started := time.Now()
		out, err := Wait(ctx, "parent", WaitArgs{AgentIDs: []string{"slow", "failure"}, FailFast: true, MaxWait: new(60)}, host)
		if err != nil || time.Since(started) > 0 || len(observed) != 0 || out.Content != `[{"status_only":true},{}]` {
			t.Fatalf("fail-fast wait elapsed %v, observed=%v, out=%+v, err=%v", time.Since(started), observed, out, err)
		}
	})
}

type budgetHost struct {
	scopedAttachHost
	collected []string
}

func (h *budgetHost) Snapshot(ctx context.Context, parent string, ids []string) []State {
	states := h.scopedAttachHost.Snapshot(ctx, parent, ids)
	for i := range states {
		if states[i].ID == "ready" {
			states[i].Record.Status = "completed"
		}
	}
	return states
}

func (h *budgetHost) Wait(_ context.Context, _ any, budget time.Duration) bool {
	<-time.After(budget)
	return false
}

func (h *budgetHost) Deliver(_ context.Context, record session.AgentRun, _ any) core.ToolOutput {
	if record.Status == "completed" {
		h.collected = append(h.collected, record.ID)
	}
	return core.TextOutput("{}")
}

func TestWaitAgentDefaultBudgetAndExplicitZero(t *testing.T) {
	for _, tc := range []struct {
		args      string
		seconds   int
		collected bool
	}{
		{`{"agent_ids":["slow","ready"]}`, 240, true},
		{`{"agent_ids":["slow","ready"],"max_wait":null}`, 240, true},
		{`{"agent_ids":["slow","ready"],"max_wait":0}`, 0, true},
		{`{"agent_ids":["slow","ready"],"mode":"peek"}`, 0, false},
	} {
		t.Run(tc.args, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				args, err := DecodeArgs([]byte(tc.args))
				must.NoErr(t, err)
				host := &budgetHost{}
				started := time.Now()
				_, err = Wait(t.Context(), "parent", args, host)
				if elapsed := time.Since(started); err != nil || elapsed != time.Duration(tc.seconds)*time.Second || (len(host.collected) == 1) != tc.collected {
					t.Fatalf("wait elapsed %v, collected=%v, err=%v", elapsed, host.collected, err)
				}
			})
		})
	}
}

// finishingHost has a completed run whose final save ends only once a caller
// waits for it.
type finishingHost struct {
	scopedAttachHost
	done  chan struct{}
	early bool
}

func (h *finishingHost) Snapshot(ctx context.Context, parent string, ids []string) []State {
	states := h.scopedAttachHost.Snapshot(ctx, parent, ids)
	for i := range states {
		states[i].Record.Status, states[i].Done = "completed", h.done
	}
	return states
}

func (h *finishingHost) Attach(handle any) any {
	close(h.done)
	return h.scopedAttachHost.Attach(handle)
}

func (h *finishingHost) Deliver(ctx context.Context, record session.AgentRun, handle any) core.ToolOutput {
	select {
	case <-h.done:
	default:
		h.early = true
	}
	return h.scopedAttachHost.Deliver(ctx, record, handle)
}

func TestWaitAgentCollectsCompletedRunOnlyAfterItsFinalSave(t *testing.T) {
	for name, args := range map[string]WaitArgs{
		"all":       {},
		"any":       {ReturnWhen: "any"},
		"fail_fast": {FailFast: true},
	} {
		t.Run(name, func(t *testing.T) {
			host := &finishingHost{done: make(chan struct{})}
			args.AgentIDs, args.MaxWait = []string{"child"}, new(60)
			out, err := Wait(t.Context(), "parent", args, host)
			if err != nil || host.early || out.Content != "[{}]" {
				t.Fatalf("collected before the save finished=%v, out=%+v, err=%v", host.early, out, err)
			}
		})
	}
}

func TestWaitAgentAnyParksCodeModePermit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &failFastHost{done: make(chan struct{}), slow: make(chan struct{}), ready: make(chan struct{})}
		var parked, resumed bool
		ctx := core.ContextWithCodeModeToolPause(t.Context(), func() (func() error, error) {
			parked = true
			return func() error { resumed = true; return nil }, nil
		})
		// The default budget expires while the child is outstanding. Resuming
		// under the caller's context (not the expired budget) must succeed.
		start := time.Now()
		_, err := Wait(ctx, "parent", WaitArgs{AgentIDs: []string{"slow"}, ReturnWhen: "any"}, host)
		if err != nil || !parked || !resumed || time.Since(start) != 240*time.Second {
			t.Fatalf("code-mode any: parked=%v resumed=%v elapsed=%v err=%v", parked, resumed, time.Since(start), err)
		}
	})
}

// The second child is already terminal when we take the snapshot. Its final
// save completes while we are attaching to the first, still-running child.
type settlingSiblingHost struct {
	scopedAttachHost
	slow, saved chan struct{}
}

func (h *settlingSiblingHost) Snapshot(ctx context.Context, parent string, ids []string) []State {
	states := h.scopedAttachHost.Snapshot(ctx, parent, ids)
	states[0].Done = h.slow
	states[1].Done, states[1].Record.Status = h.saved, "failed"
	return states
}

func (h *settlingSiblingHost) Attach(handle any) any {
	if handle == "slow" {
		close(h.saved)
	}
	return h.scopedAttachHost.Attach(handle)
}

func TestWaitAgentSettlementDuringAttachment(t *testing.T) {
	for name, args := range map[string]WaitArgs{"any": {ReturnWhen: "any"}, "fail_fast": {FailFast: true}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				host := &settlingSiblingHost{slow: make(chan struct{}), saved: make(chan struct{})}
				args.AgentIDs, args.MaxWait = []string{"slow", "saved"}, new(60)
				start := time.Now()
				out, err := Wait(t.Context(), "parent", args, host)
				must.NoErr(t, err)
				if time.Since(start) != 0 || out.Content != `[{"status_only":true},{}]` {
					t.Fatalf("settled sibling waited %s: %s", time.Since(start), out.Content)
				}
			})
		})
	}
}
