package tools

import (
	"context"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/agentrun"
	"github.com/term-llm/term-llm/internal/tools/agentwait"
	"github.com/term-llm/term-llm/internal/tools/agentwake"
)

type agentWaitHost struct {
	ctx context.Context
	m   *agentManager
}

func (h *agentWaitHost) Snapshot(ctx context.Context, parent string, ids []string) []agentwait.State {
	states := make([]agentwait.State, 0, len(ids))
	for _, id := range ids {
		record, entry, err := h.m.get(ctx, id, parent)
		state := agentwait.State{ID: id, Record: record, Err: err}
		if scope := agentCollectionScope(ctx); scope != nil && err == nil && state.Record.CollectedAt.IsZero() {
			state.Record.CollectedAt = scope.CollectedAt(id, state.Record.RunGeneration)
		}
		if entry != nil {
			state.Handle, state.Done = entry, entry.done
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
	if !record.CollectedAt.IsZero() {
		// In particular, don't commit a previous provisional collection just
		// because another collect call reads the same generation's text.
		out := h.m.output(ctx, record, entry)
		out.Media = nil
		return out
	}
	return h.m.deliver(ctx, record, entry)
}

func (h *agentWaitHost) Status(ctx context.Context, record session.AgentRun) string {
	record.Output, record.Error, record.Media = "", "", nil
	return h.m.output(ctx, record, nil).Content
}

func (h *agentWaitHost) Watch(ctx context.Context, parent string, a agentwait.WaitArgs) (agentwake.Registration, error) {
	return agentwake.Register(ctx, parent, a.AgentIDs, a.ReturnWhen, a.FailFast, a.Note, h.m.store, watchResolver(), func(ctx context.Context, id, parent string) (session.AgentRun, error) {
		record, _, err := h.m.get(ctx, id, parent)
		return record, err
	})
}

func agentTerminal(status string) bool { return agentrun.Terminal(status) }
