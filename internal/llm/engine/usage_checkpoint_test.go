package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// usageGateTool lets a test hold a tool open and see how many have finished.
type usageGateTool struct {
	entered, release chan struct{}
	finished         atomic.Int64
}

func (t *usageGateTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "gate_tool", Description: "waits when gated", Schema: map[string]any{"type": "object"}}
}
func (t *usageGateTool) Preview(json.RawMessage) string { return "" }
func (t *usageGateTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	defer t.finished.Add(1)
	if t.entered == nil {
		return core.TextOutput("ok"), nil
	}
	t.entered <- struct{}{}
	select {
	case <-t.release:
	case <-time.After(2 * time.Second): // The assertion on finished tools reports this.
	case <-ctx.Done():
	}
	return core.TextOutput("ok"), nil
}

// inlineUsageProvider runs its own tool loop and reports each model call's
// usage around the tool that call asked for, as claude-bin does.
type inlineUsageProvider struct {
	inline bool
	calls  []core.Usage
	final  core.Usage
	// usageDuringTool reports a call's usage once its tool is already running,
	// the order a CLI produces when it starts tools before the response ends.
	usageDuringTool chan struct{}
	streams         int
}

func (p *inlineUsageProvider) Name() string       { return "inline-usage-fake" }
func (p *inlineUsageProvider) Credential() string { return "test" }
func (p *inlineUsageProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true, InlineToolLoop: p.inline, OrderedInlineToolEvents: p.inline}
}

func (p *inlineUsageProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.streams++
	followUp := p.streams > 1 // An engine-run loop asks again after the tools.
	return corestream.New(ctx, func(ctx context.Context, send corestream.Sender) error {
		if followUp {
			return send.Send(core.Event{Type: core.EventTextDelta, Text: "done"})
		}
		for i := range p.calls {
			id := fmt.Sprintf("call-%d", i+1)
			response := make(chan core.ToolExecutionResponse, 1)
			events := []core.Event{
				{Type: core.EventTextDelta, Text: "working "},
				{Type: core.EventUsageCheckpoint, Use: &p.calls[i]},
				{Type: core.EventToolCall, ToolCallID: id, ToolName: "gate_tool", Tool: &core.ToolCall{ID: id, Name: "gate_tool", Arguments: json.RawMessage(`{}`)}, ToolResponse: response},
			}
			if p.usageDuringTool != nil {
				events[1], events[2] = events[2], events[1]
			}
			for n, event := range events {
				if p.usageDuringTool != nil && n == 2 {
					select {
					case <-p.usageDuringTool:
					case <-ctx.Done():
						return ctx.Err()
					}
				}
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

func TestUsageCheckpointsDuringProviderToolLoop(t *testing.T) {
	calls := []core.Usage{
		{InputTokens: 10, OutputTokens: 2, CachedInputTokens: 100, CacheWriteTokens: 30},
		{InputTokens: 11, OutputTokens: 3, CachedInputTokens: 130},
	}
	final := core.Usage{InputTokens: 12, OutputTokens: 40, CachedInputTokens: 141}
	total := core.TurnMetrics{InputTokens: 33, OutputTokens: 45, CachedInputTokens: 371, CacheWriteTokens: 30, ToolCalls: 2}
	// The last call asks for no tool, so its usage completes the turn.
	rest := core.TurnMetrics{InputTokens: 12, OutputTokens: 40, CachedInputTokens: 141, ToolCalls: 2}
	for _, tc := range []struct {
		name                         string
		inline, install, duringTool  bool
		recordErr                    error
		wantCheckpoints              []core.Usage
		wantTurn                     core.TurnMetrics
		wantFinishedBeforeCheckpoint []int64
	}{
		// A call is handed over when its tool call commits it and before that
		// tool runs; the turn then reports only what no checkpoint took.
		{name: "provider tool loop", inline: true, install: true, wantCheckpoints: calls, wantTurn: rest, wantFinishedBeforeCheckpoint: []int64{0, 1}},
		{name: "usage arrives while the tool runs", inline: true, install: true, duringTool: true, wantCheckpoints: calls, wantTurn: rest, wantFinishedBeforeCheckpoint: []int64{0, 1}},
		{name: "host records nothing", inline: true, install: true, recordErr: errors.New("store unavailable"), wantTurn: total},
		{name: "no host callback", inline: true, wantTurn: total},
		// An engine-run loop completes a turn per model call; nothing to checkpoint.
		{name: "engine tool loop", install: true, wantTurn: total},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := &usageGateTool{}
			provider := &inlineUsageProvider{inline: tc.inline, calls: calls, final: final}
			if tc.duringTool {
				tool.entered, tool.release = make(chan struct{}), make(chan struct{}, len(calls))
				provider.usageDuringTool = tool.entered
			}
			registry := NewToolRegistry()
			registry.Register(tool)
			engine := NewEngine(provider, registry)

			var mu sync.Mutex
			var offered, checkpoints []core.Usage
			var finishedBefore []int64
			var turns []core.TurnMetrics
			if tc.install {
				engine.SetUsageCheckpointCallback(func(_ context.Context, _ int, usage core.Usage) error {
					mu.Lock()
					defer mu.Unlock()
					offered = append(offered, usage)
					if tc.recordErr != nil {
						return tc.recordErr
					}
					checkpoints = append(checkpoints, usage)
					finishedBefore = append(finishedBefore, tool.finished.Load())
					if tc.duringTool {
						tool.release <- struct{}{}
					}
					return nil
				})
			}
			engine.SetTurnCompletedCallback(func(_ context.Context, _ int, _ []core.Message, metrics core.TurnMetrics) error {
				mu.Lock()
				defer mu.Unlock()
				turns = append(turns, metrics)
				return nil
			})

			stream, err := engine.Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("test")}, Tools: []core.ToolSpec{tool.Spec()}})
			must.NoErr(t, err)
			defer stream.Close()
			var usageEvents []core.Usage
			for {
				event, err := stream.Recv()
				if err == io.EOF {
					break
				}
				if err != nil || event.Err != nil {
					t.Fatalf("stream: %v / %v", err, event.Err)
				}
				switch event.Type {
				case core.EventUsageCheckpoint:
					t.Fatal("internal usage checkpoint escaped the engine")
				case core.EventUsage:
					usageEvents = append(usageEvents, *event.Use)
				}
			}
			wantUsage := final
			for _, call := range calls {
				wantUsage.Add(call)
			}
			if len(usageEvents) != 1 || usageEvents[0] != wantUsage {
				t.Fatalf("public usage events = %+v, want exactly one aggregate %+v", usageEvents, wantUsage)
			}

			mu.Lock()
			defer mu.Unlock()
			if len(checkpoints) != len(tc.wantCheckpoints) {
				t.Fatalf("checkpoints = %+v, want %+v", checkpoints, tc.wantCheckpoints)
			}
			for i, want := range tc.wantCheckpoints {
				if checkpoints[i] != want {
					t.Errorf("checkpoint %d = %+v, want %+v", i+1, checkpoints[i], want)
				}
				if finishedBefore[i] != tc.wantFinishedBeforeCheckpoint[i] {
					t.Errorf("checkpoint %d arrived after %d tools finished, want %d", i+1, finishedBefore[i], tc.wantFinishedBeforeCheckpoint[i])
				}
			}
			if tc.recordErr != nil && len(offered) == 0 {
				t.Error("host was never offered the usage")
			}
			if len(turns) == 0 || turns[0] != tc.wantTurn || (tc.inline && len(turns) != 1) {
				t.Fatalf("turn metrics = %+v, want %+v", turns, tc.wantTurn)
			}
		})
	}
}
