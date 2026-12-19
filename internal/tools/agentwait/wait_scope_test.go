package agentwait

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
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

func (h *scopedAttachHost) Output(_ context.Context, record session.AgentRun) core.ToolOutput {
	return core.TextOutput("{}")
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
