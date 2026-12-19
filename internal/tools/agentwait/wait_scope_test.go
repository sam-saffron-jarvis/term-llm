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
	if _, err := Wait(context.Background(), "parent", WaitArgs{AgentIDs: []string{"a", "b"}, MaxWait: 30}, host); err != nil {
		t.Fatal(err)
	}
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
		out, err := Wait(ctx, "parent", WaitArgs{AgentIDs: []string{"slow", "failure"}, FailFast: true, MaxWait: 60}, host)
		if err != nil || time.Since(started) > 0 || len(observed) != 0 || out.Content != `[{"status_only":true},{}]` {
			t.Fatalf("fail-fast wait elapsed %v, observed=%v, out=%+v, err=%v", time.Since(started), observed, out, err)
		}
	})
}
