package tools

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
	"github.com/term-llm/term-llm/internal/tools/agentwait"
)

type agentWaitHost struct {
	ctx context.Context
	m   *agentManager
}

func (h *agentWaitHost) Snapshot(ctx context.Context, parent string, ids []string) []agentwait.State {
	states := make([]agentwait.State, 0, len(ids))
	for _, id := range ids {
		record, entry, err := h.m.get(ctx, id, parent)
		state := agentwait.State{ID: id, Record: record, Handle: entry, Err: err}
		if scope := agentCollectionScope(ctx); scope != nil && err == nil && state.Record.CollectedAt.IsZero() {
			state.Record.CollectedAt = scope.CollectedAt(id, state.Record.RunGeneration)
		}
		if entry != nil {
			state.Done = entry.done
		}
		states = append(states, state)
	}
	return states
}

func (h *agentWaitHost) Attach(handle any) any {
	entry, ok := handle.(*agentEntry)
	if !ok || entry == nil || entry.finished() {
		return nil
	}
	return h.m.attach(entry, SubagentEventCallbackFromContext(h.ctx), core.CallIDFromContext(h.ctx))
}

func (h *agentWaitHost) Detach(handle any, token any) {
	entry, ok := handle.(*agentEntry)
	attached, ok2 := token.(*agentAttachment)
	if ok && ok2 {
		h.m.detach(entry, attached)
	}
}

func (h *agentWaitHost) Wait(ctx context.Context, handle any, budget time.Duration) bool {
	entry, ok := handle.(*agentEntry)
	if !ok || entry == nil {
		return false
	}
	return h.m.wait(ctx, entry, budget)
}

func (h *agentWaitHost) Deliver(ctx context.Context, record session.AgentRun, handle any) core.ToolOutput {
	entry, _ := handle.(*agentEntry)
	return h.m.deliver(ctx, record, entry)
}

func (h *agentWaitHost) Output(ctx context.Context, record session.AgentRun) core.ToolOutput {
	return h.m.output(ctx, record, nil)
}

func agentTerminal(status string) bool { return agentrun.Terminal(status) }
