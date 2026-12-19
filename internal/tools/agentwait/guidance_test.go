package agentwait

import (
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentctx"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

// A receipt can inspect capabilities but shouldn't query storage.
type watchCapabilities struct {
	session.AgentRunDeliveryStore
	session.AgentWatchStore
}

func TestRunningNextReportsOnlyAvailableWaits(t *testing.T) {
	base := core.ContextWithSessionID(t.Context(), "parent")
	web := agentctx.ContextWithQueueAgentOrigin(base, agentctx.QueueAgentOriginContext{Origin: "web", SessionID: "parent"})
	eager := agentctx.ContextWithAgentCompletionWake(web, func(string) {})
	barrier := agentwake.ContextWithWatchHost(base)
	for _, tc := range []struct {
		name string
		ctx  string
		edit func(*session.AgentRun)
		want string
	}{
		{name: "stored eager preference without host authority", ctx: "web", want: `"max_wait":240`},
		{name: "trusted eager", ctx: "eager", want: "when this child finishes"},
		{name: "ordinary barrier", ctx: "eager", edit: func(r *session.AgentRun) { r.NotifyWhenDone = false }, want: "when all children finish"},
		{name: "delegated host", ctx: "barrier", want: "mode watch, then yield"},
		{name: "restricted", ctx: "restricted", want: `"max_wait":240`},
		{name: "suppressed", ctx: "eager", edit: func(r *session.AgentRun) { r.WakeSuppressed = true }, want: `"max_wait":240`},
		{name: "already notified", ctx: "eager", edit: func(r *session.AgentRun) { r.NotifiedAt = time.Now() }, want: `"max_wait":240`},
		{name: "foreign parent", ctx: "eager", edit: func(r *session.AgentRun) { r.ParentSessionID = "foreign" }, want: `"max_wait":240`},
		{name: "approval", ctx: "eager", edit: func(r *session.AgentRun) { r.Status = "awaiting_approval" }, want: "pending approval"},
		{name: "remote", ctx: "eager", edit: func(r *session.AgentRun) { r.Status = "running_elsewhere" }, want: "Another host owns"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := session.AgentRun{ID: "child", ParentSessionID: "parent", Status: "running", NotifyOrigin: "web", NotifyWhenDone: true}
			if tc.edit != nil {
				tc.edit(&run)
			}
			ctx := eager
			switch tc.ctx {
			case "web":
				ctx = web
			case "barrier":
				ctx = barrier
			case "restricted":
				ctx = agentctx.ContextWithAgentLifecycleRestricted(barrier)
			}
			next := RunningNext(ctx, watchCapabilities{}, run, run.Status != "running_elsewhere")
			if !strings.Contains(next, tc.want) || (strings.Contains(next, "wakes") != (tc.name == "trusted eager" || tc.name == "ordinary barrier" || tc.name == "delegated host")) {
				t.Fatalf("hint = %q, want %q with truthful wake guidance", next, tc.want)
			}
		})
	}
	if next := RunningNext(eager, nil, session.AgentRun{ID: "child", ParentSessionID: "parent", Status: "queued"}, true); strings.Contains(next, "wakes") || !strings.Contains(next, `"max_wait":240`) {
		t.Fatalf("no durable store hint = %q", next)
	}
}
