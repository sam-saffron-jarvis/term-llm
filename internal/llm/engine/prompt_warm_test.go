package engine

import (
	"context"
	"encoding/json"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
)

// warmProvider offers to warm every request.
type warmProvider struct {
	*mockprovider.MockProvider
	sent int
}

func (p *warmProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if capture := core.PromptWarmCapture(ctx); capture != nil {
		capture(core.PromptWarm{Model: "wire", Started: time.Now(), Interval: time.Minute, Send: func(context.Context) (core.Usage, error) {
			p.sent++
			return core.Usage{CachedInputTokens: 5000}, nil
		}})
	}
	return p.MockProvider.Stream(ctx, req)
}

type minuteTool struct{}

func (minuteTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "slow", Schema: map[string]any{"type": "object"}}
}
func (minuteTool) Preview(json.RawMessage) string { return "" }
func (minuteTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	time.Sleep(90 * time.Second)
	return core.TextOutput("done"), nil
}

type warmRecords struct{ recorded int }

func (*warmRecords) LoadSessionRecord(context.Context, string, string) ([]byte, error) {
	return nil, nil
}
func (*warmRecords) SaveSessionRecord(context.Context, string, string, []byte) error { return nil }
func (r *warmRecords) RecordPromptWarm(_ context.Context, sessionID, model string, u core.Usage) error {
	if sessionID == "chat" && model == "selected" && u.CachedInputTokens == 5000 {
		r.recorded++
	}
	return nil
}

func TestEngineWarmsPromptsOnlyBetweenTurns(t *testing.T) {
	for name, tc := range map[string]struct {
		enabled  bool
		maxTurns int
		want     int
	}{
		"slow tool": {true, 5, 1},
		"disabled":  {false, 5, 0},
		"last turn": {true, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &warmProvider{MockProvider: mockprovider.NewMockProvider("mock")}
				provider.AddToolCall("1", "slow", map[string]any{}).AddTextResponse("finished")
				records := &warmRecords{}
				engine := NewEngine(provider, nil)
				engine.RegisterTool(minuteTool{})
				engine.SetSessionRecords(records)
				engine.SetPromptWarming(tc.enabled)
				stream, err := engine.Stream(t.Context(), core.Request{
					SessionID: "chat", Model: "selected", MaxTurns: tc.maxTurns,
					Messages: []core.Message{core.UserText("go")}, Tools: []core.ToolSpec{minuteTool{}.Spec()},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				for {
					if _, err := stream.Recv(); err != nil {
						break // The last turn ends with an error about the limit.
					}
				}
				if provider.sent != tc.want || records.recorded != tc.want {
					t.Errorf("sent %d and recorded %d warming requests, want %d", provider.sent, records.recorded, tc.want)
				}
			})
		})
	}
}

// compactingProvider answers the summary request of a compaction, so that the
// scripted turns stay in order.
type compactingProvider struct {
	*warmProvider
	summaries int
}

func (p *compactingProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if isLifecycleSummaryRequest(req) {
		p.summaries++
		return &sliceStream{events: []core.Event{{Type: core.EventTextDelta, Text: "summary"}}}, nil
	}
	return p.warmProvider.Stream(ctx, req)
}

// Compacting before the tools run replaces the prompt that would be warmed.
func TestEngineDoesNotWarmACompactedPrompt(t *testing.T) {
	for name, tc := range map[string]struct{ promptTokens, summaries, warmed int }{
		"below the hard threshold": {500, 0, 1},
		"above the hard threshold": {950, 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				provider := &compactingProvider{warmProvider: &warmProvider{MockProvider: mockprovider.NewMockProvider("mock")}}
				provider.AddTurn(mockprovider.MockTurn{
					ToolCalls: []core.ToolCall{{ID: "1", Name: "slow", Arguments: json.RawMessage(`{}`)}},
					Usage:     core.Usage{InputTokens: tc.promptTokens, OutputTokens: 1},
				}).AddTextResponse("finished")
				registry := NewToolRegistry()
				registry.Register(minuteTool{})
				engine := newLifecycleTestEngine(t, "warm-compaction-"+name[:5], 1000, provider, registry)
				engine.SetPromptWarming(true)
				stream, err := engine.Stream(t.Context(), core.Request{
					Model: "warm-compaction-" + name[:5], MaxTurns: 5, Tools: registry.AllSpecs(),
					Messages: []core.Message{core.UserText("first"), core.AssistantText("answer"), core.UserText("go")},
				})
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Close()
				for {
					if _, err := stream.Recv(); err == io.EOF {
						break
					} else if err != nil {
						t.Fatal(err)
					}
				}
				if provider.summaries != tc.summaries || provider.sent != tc.warmed {
					t.Errorf("compacted %d times and warmed %d times, want %d and %d", provider.summaries, provider.sent, tc.summaries, tc.warmed)
				}
			})
		})
	}
}

func TestEngineReportsWarmingForTheSwitchedModel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &warmProvider{MockProvider: mockprovider.NewMockProvider("mock")}
		provider.AddToolCall("1", "slow", map[string]any{}).AddTextResponse("finished")
		records := &warmRecords{}
		engine := NewEngine(provider, nil)
		engine.RegisterTool(minuteTool{})
		engine.SetSessionRecords(records)
		engine.SetPromptWarming(true)
		// Applied while the first turn opens.
		engine.QueueRequestModelSwitch("selected")
		stream, err := engine.Stream(t.Context(), core.Request{
			SessionID: "chat", Model: "previous", MaxTurns: 5,
			Messages: []core.Message{core.UserText("go")}, Tools: []core.ToolSpec{minuteTool{}.Spec()},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		var warmed []core.Event
		for {
			event, err := stream.Recv()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			if event.Type == core.EventCacheWarm {
				warmed = append(warmed, event)
			}
		}
		if records.recorded != 1 || len(warmed) != 1 || warmed[0].Model != "selected" || warmed[0].Use == nil || warmed[0].Use.CachedInputTokens != 5000 {
			t.Errorf("recorded %d, events %+v", records.recorded, warmed)
		}
	})
}
