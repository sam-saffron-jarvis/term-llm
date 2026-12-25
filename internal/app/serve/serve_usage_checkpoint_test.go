package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

// toolLoopUsageProvider stands in for claude-bin: one provider turn runs the
// whole tool loop and reports each model call's usage before the tool it asked for.
type toolLoopUsageProvider struct {
	calls []core.Usage
	final core.Usage
}

func (p *toolLoopUsageProvider) Name() string       { return "mock" }
func (p *toolLoopUsageProvider) Credential() string { return "mock" }
func (p *toolLoopUsageProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true, ManagesOwnContext: true, InlineToolLoop: true, OrderedInlineToolEvents: true}
}

func (p *toolLoopUsageProvider) Stream(ctx context.Context, _ core.Request) (core.Stream, error) {
	return corestream.New(ctx, func(ctx context.Context, send corestream.Sender) error {
		for i := range p.calls {
			id := fmt.Sprintf("call-%d", i+1)
			response := make(chan core.ToolExecutionResponse, 1)
			for _, event := range []core.Event{
				{Type: core.EventTextDelta, Text: "working "},
				{Type: core.EventUsageCheckpoint, Use: &p.calls[i]},
				{Type: core.EventToolCall, ToolCallID: id, ToolName: "gated_tool", Tool: &core.ToolCall{ID: id, Name: "gated_tool", Arguments: json.RawMessage(`{}`)}, ToolResponse: response},
			} {
				if err := send.Send(event); err != nil {
					return err
				}
			}
			select {
			case <-response:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		total := p.final
		for _, usage := range p.calls {
			total.Add(usage)
		}
		if err := send.Send(core.Event{Type: core.EventUsage, Use: &total}); err != nil {
			return err
		}
		return send.Send(core.Event{Type: core.EventTextDelta, Text: "done"})
	}), nil
}

type gatedTool struct{ entered, release chan struct{} }

func (gatedTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "gated_tool", Description: "waits for the test", Schema: map[string]any{"type": "object"}}
}
func (gatedTool) Preview(json.RawMessage) string { return "" }
func (g gatedTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	g.entered <- struct{}{}
	select {
	case <-g.release:
		return core.ToolOutput{Content: "ok"}, nil
	case <-ctx.Done():
		return core.ToolOutput{}, ctx.Err()
	}
}

// A delegated claude-bin run is one long provider turn. Its tokens must reach
// the session row, and so the Activity sheet, while it is still working.
func TestActivityShowsLiveChildTokensDuringProviderToolLoop(t *testing.T) {
	store := sessiontest.New(t)
	createActiveTestSession(t, store, "parent", "")
	createActiveTestSession(t, store, "child", "parent")
	calls := []core.Usage{
		{InputTokens: 10, OutputTokens: 2, CachedInputTokens: 100, CacheWriteTokens: 30},
		{InputTokens: 11, OutputTokens: 3, CachedInputTokens: 130},
	}
	provider := &toolLoopUsageProvider{calls: calls, final: core.Usage{InputTokens: 12, OutputTokens: 40, CachedInputTokens: 141}}
	tool := gatedTool{entered: make(chan struct{}), release: make(chan struct{})}
	registry := engine.NewToolRegistry()
	registry.Register(tool)
	rt := &serveRuntime{provider: provider, providerKey: "mock", engine: engine.NewEngine(provider, registry), defaultModel: "mock-model", store: store}
	rt.Touch()
	srv := &serveServer{store: store, responseRuns: newServeResponseRunManager()}
	defer srv.responseRuns.Close()

	run, err := srv.startResponseRun(rt, true, false, []core.Message{core.UserText("work")}, core.Request{
		SessionID: "child", Tools: []core.ToolSpec{tool.Spec()},
	}, "child", startResponseRunOptions{})
	must.NoErr(t, err)
	var reported core.Usage
	for i, call := range calls {
		select {
		case <-tool.entered:
		case <-time.After(3 * time.Second):
			t.Fatalf("tool %d never started", i+1)
		}
		reported.Add(call)
		row, err := store.Get(t.Context(), "child")
		if err != nil || row == nil {
			t.Fatalf("child session: %v", err)
		}
		if got := (core.Usage{InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, CachedInputTokens: row.CachedInputTokens, CacheWriteTokens: row.CacheWriteTokens}); got != reported {
			t.Fatalf("durable usage while tool %d runs = %+v, want %+v", i+1, got, reported)
		}
		// The turn has not completed, so it is not counted yet.
		if row.LLMTurns != 0 {
			t.Fatalf("llm turns while the provider turn is running = %d", row.LLMTurns)
		}
		_, activity := getActiveActivity(t, srv, "")
		if len(activity.Agents) != 1 || activity.Agents[0].InputTokens != reported.InputTokens || activity.Agents[0].OutputTokens != reported.OutputTokens {
			t.Fatalf("Activity while tool %d runs = %+v, want the child's live tokens %+v", i+1, activity.Agents, reported)
		}
		tool.release <- struct{}{}
	}
	waitActiveRunSettled(t, run)
	reported.Add(provider.final)
	row, err := store.Get(t.Context(), "child")
	if err != nil || row == nil {
		t.Fatalf("child session: %v", err)
	}
	if got := (core.Usage{InputTokens: row.InputTokens, OutputTokens: row.OutputTokens, CachedInputTokens: row.CachedInputTokens, CacheWriteTokens: row.CacheWriteTokens}); got != reported {
		t.Fatalf("durable usage after the run = %+v, want each call counted once: %+v", got, reported)
	}
	if row.LLMTurns != 1 || row.ToolCalls != len(calls) {
		t.Fatalf("turn accounting = %d turns, %d tool calls; want one provider turn and %d tool calls", row.LLMTurns, row.ToolCalls, len(calls))
	}
	usage, err := store.ListModelUsage(t.Context(), "child")
	if err != nil || len(usage) != 1 {
		t.Fatalf("model usage rows = %+v, %v", usage, err)
	}
	if got := usage[0]; got.InputTokens != reported.InputTokens || got.OutputTokens != reported.OutputTokens || got.CachedInputTokens != reported.CachedInputTokens || got.CacheWriteTokens != reported.CacheWriteTokens || got.LLMTurns != 1 || got.ToolCalls != len(calls) {
		t.Fatalf("per-model attribution = %+v, want the session totals", got)
	}
}
