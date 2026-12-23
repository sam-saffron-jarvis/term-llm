package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
)

// An unusable inline brief falls back to the isolated summarizer. The provider
// conversation is reset first, so nothing continues from the failed exchange,
// and the failed attempt's usage is still counted.
func TestRunLoopInlineCompactionFallsBackToIsolatedSummarizer(t *testing.T) {
	useTestInputLimit(t, "fake", "compact-fallback", 100)
	provider := &fakeProvider{script: func(call int, req core.Request) []core.Event {
		last := ""
		if len(req.Messages) > 0 {
			last = core.CollectTextParts(req.Messages[len(req.Messages)-1].Parts)
		}
		switch {
		case req.Ephemeral && strings.Contains(last, CompactionPrompt):
			return []core.Event{{Type: core.EventTextDelta, Text: "isolated summary"}, {Type: core.EventUsage, Use: &core.Usage{InputTokens: 40}}}
		case strings.Contains(last, CompactionPrompt):
			return []core.Event{
				{Type: core.EventTextDelta, Text: "Let me check this first."},
				{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "tool", Name: "dummy"}},
				{Type: core.EventUsage, Use: &core.Usage{InputTokens: 5, CachedInputTokens: 90}},
			}
		default:
			return []core.Event{{Type: core.EventTextDelta, Text: "ok"}, {Type: core.EventUsage, Use: &core.Usage{InputTokens: 10, OutputTokens: 1}}}
		}
	}}
	e := NewEngine(provider, nil)
	e.ConfigureContextManagement(provider, "fake", "compact-fallback", true)
	var usage core.Usage
	e.SetCompactionCallback(func(_ context.Context, result *CompactionResult) error {
		usage = result.Usage
		return nil
	})

	stream, err := e.Stream(context.Background(), core.Request{
		Model: "compact-fallback",
		Messages: []core.Message{
			core.SystemText("system"),
			core.UserText(strings.Repeat("user history ", 120)),
			core.AssistantText("previous answer"),
			core.UserText("follow up"),
		},
		Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}},
	})
	if err != nil {
		t.Fatalf("Stream() error = %v", err)
	}
	defer stream.Close()
	drainStream(t, stream)

	if len(provider.calls) != 3 || provider.calls[0].Ephemeral || !provider.calls[1].Ephemeral || provider.calls[2].Ephemeral {
		t.Fatalf("provider calls = %d, want inline brief, isolated summarizer, resumed turn", len(provider.calls))
	}
	if got := core.CollectTextParts(provider.calls[2].Messages[1].Parts); !strings.Contains(got, "isolated summary") {
		t.Fatalf("resumed request did not use the isolated summary: %.120q", got)
	}
	// One reset after the failed inline brief, one when the summary applies.
	if provider.resetCalls != 2 {
		t.Fatalf("provider resets = %d, want 2", provider.resetCalls)
	}
	if usage.CachedInputTokens != 90 || usage.InputTokens != 45 {
		t.Fatalf("compaction usage = %+v, want the failed inline attempt plus the summarizer", usage)
	}
}

// Between runs, CompactConversation asks for the summary on the last turn's
// settings, and only for that session; anything else uses the fallback.
func TestCompactConversationReusesLastTurnRequest(t *testing.T) {
	provider := &fakeProvider{script: func(call int, req core.Request) []core.Event {
		if strings.Contains(core.CollectTextParts(req.Messages[len(req.Messages)-1].Parts), CompactionPrompt) {
			return []core.Event{{Type: core.EventTextDelta, Text: "manual brief"}, {Type: core.EventUsage, Use: &core.Usage{CachedInputTokens: 50, InputTokens: 5}}}
		}
		return []core.Event{{Type: core.EventTextDelta, Text: "answer"}}
	}}
	e := NewEngine(provider, nil)
	history := []core.Message{core.SystemText("system"), core.UserText("question")}
	turnReq := core.Request{
		SessionID: "s1", CacheRoutingID: "route", Model: "m", ReasoningEffort: "high", Messages: history,
		Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}},
	}
	stream, err := e.Stream(context.Background(), turnReq)
	if err != nil {
		t.Fatal(err)
	}
	drainStream(t, stream)
	stream.Close()

	next := append(append([]core.Message(nil), history...), core.AssistantText("answer"))
	config := DefaultCompactionConfig()
	fallbackRuns := 0
	fallback := func() (*CompactionResult, error) {
		fallbackRuns++
		return &CompactionResult{Summary: "isolated"}, nil
	}
	result, err := e.CompactConversation(context.Background(), core.Request{SessionID: "s1", CacheRoutingID: "route", Messages: next}, config, fallback)
	if err != nil || fallbackRuns != 0 || !strings.Contains(result.Summary, "manual brief") {
		t.Fatalf("CompactConversation = %+v, %v (fallback runs %d)", result, err, fallbackRuns)
	}
	turn, summary := provider.calls[0], provider.calls[1]
	if summary.Ephemeral || summary.Model != "m" || summary.ReasoningEffort != "high" || summary.CacheRoutingID != "route" || len(summary.Tools) != 1 || summary.ToolChoice != turn.ToolChoice {
		t.Fatalf("summary request %+v does not reuse the turn's settings", summary)
	}
	if last := core.CollectTextParts(summary.Messages[len(summary.Messages)-1].Parts); last != CompactionPrompt || len(summary.Messages) != len(next)+1 {
		t.Fatalf("summary messages = %d ending %.40q, want the next turn's history plus the prompt", len(summary.Messages), last)
	}
	if provider.resetCalls != 1 || result.Usage.CachedInputTokens != 50 {
		t.Fatalf("resets = %d, usage = %+v", provider.resetCalls, result.Usage)
	}

	for _, request := range []core.Request{
		{SessionID: "other", CacheRoutingID: "route", Messages: next},
		{SessionID: "s1", CacheRoutingID: "rotated", Messages: next},
	} {
		if _, err := e.CompactConversation(context.Background(), request, config, fallback); err != nil || len(provider.calls) != 2 {
			t.Fatalf("different session or route must use the fallback: err=%v calls=%d", err, len(provider.calls))
		}
	}

	e.ResetConversation()
	if _, err := e.CompactConversation(context.Background(), core.Request{SessionID: "s1", CacheRoutingID: "route", Messages: next}, config, fallback); err != nil || fallbackRuns != 3 || len(provider.calls) != 2 {
		t.Fatalf("reset conversation must use the fallback: err=%v fallback runs=%d calls=%d", err, fallbackRuns, len(provider.calls))
	}
}

func TestCompactConversationReusesSimpleTurn(t *testing.T) {
	provider := &fakeProvider{script: func(call int, _ core.Request) []core.Event {
		return []core.Event{{Type: core.EventTextDelta, Text: "reply"}}
	}}
	e := NewEngine(provider, nil)
	req := core.Request{SessionID: "s1", Model: "m", Messages: []core.Message{core.UserText("question")}}
	stream, err := e.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	drainStream(t, stream)
	stream.Close()

	req.Messages = append(req.Messages, core.AssistantText("reply"))
	_, err = e.CompactConversation(context.Background(), req, DefaultCompactionConfig(), func() (*CompactionResult, error) {
		return nil, errors.New("unexpected isolated fallback after a simple turn")
	})
	if err != nil || len(provider.calls) != 2 || provider.calls[1].Ephemeral {
		t.Fatalf("simple turn was not reused: err=%v, calls=%d", err, len(provider.calls))
	}
}

func TestCompactConversationDoesNotWaitForInlineTools(t *testing.T) {
	for _, inlineLoop := range []bool{false, true} {
		name := "unexpected-synchronous-call"
		if inlineLoop {
			name = "provider-owned-tool-loop"
		}
		t.Run(name, func(t *testing.T) {
			provider := &compactionToolProvider{inlineLoop: inlineLoop}
			e := NewEngine(provider, nil)
			req := core.Request{SessionID: "s1", Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}}, Messages: []core.Message{core.UserText("question")}}
			// Seed the last turn so the helper would reuse this tool surface.
			e.rememberTurnRequest(req)
			req.Messages = append(req.Messages, core.AssistantText("reply"))
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, err := e.CompactConversation(ctx, req, DefaultCompactionConfig(), func() (*CompactionResult, error) {
				return &CompactionResult{Summary: "isolated"}, nil
			})
			if err != nil || provider.sent == inlineLoop {
				t.Fatalf("expected isolated summary without waiting for the tool, provider stream opened=%v, err=%v", provider.sent, err)
			}
		})
	}
}

type compactionToolProvider struct {
	fakeProvider
	inlineLoop bool
	sent       bool
}

func (p *compactionToolProvider) Capabilities() core.Capabilities {
	return core.Capabilities{ToolCalls: true, InlineToolLoop: p.inlineLoop}
}

func (p *compactionToolProvider) Stream(ctx context.Context, _ core.Request) (core.Stream, error) {
	p.sent = true
	return corestream.New(ctx, func(_ context.Context, send corestream.Sender) error {
		response := make(chan core.ToolExecutionResponse, 1)
		if err := send.Send(core.Event{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "tool", Name: "dummy"}, ToolResponse: response}); err != nil {
			return err
		}
		select {
		case <-response:
			return errors.New("summary unexpectedly executed a tool")
		case <-ctx.Done():
			return ctx.Err()
		}
	}), nil
}

func TestRejectedInlineCompactionResetsProviderBeforeResuming(t *testing.T) {
	provider := &fakeProvider{}
	provider.script = func(_ int, req core.Request) []core.Event {
		if core.MessageText(req.Messages[len(req.Messages)-1]) == CompactionPrompt {
			return []core.Event{{Type: core.EventTextDelta, Text: "hidden brief"}}
		}
		if provider.resetCalls != 1 || req.CacheRoutingID != "original-route" {
			t.Errorf("resumed with resets=%d, route=%q; want a reset without route rotation", provider.resetCalls, req.CacheRoutingID)
		}
		return []core.Event{{Type: core.EventTextDelta, Text: "normal reply"}, {Type: core.EventUsage, Use: &core.Usage{InputTokens: 2, OutputTokens: 1}}}
	}
	e := NewEngine(provider, nil)
	e.SetCompaction(200, DefaultCompactionConfig())
	e.SetCompactionCallback(func(_ context.Context, _ *CompactionResult) error {
		return errors.New("synthetic save failure")
	})
	stream, err := e.Stream(context.Background(), core.Request{
		SessionID: "s1", CacheRoutingID: "original-route", Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}},
		Messages: []core.Message{core.UserText(strings.Repeat("old history ", 100)), core.AssistantText("answer"), core.UserText("question")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)
	if len(provider.calls) != 2 || core.MessageText(provider.calls[1].Messages[2]) != "question" {
		t.Fatalf("did not resume from the original history: %d provider calls", len(provider.calls))
	}
}

func TestSoftCompactionUsesIsolatedHelperForInlineToolProvider(t *testing.T) {
	provider := &fakeProvider{
		hasCapabilities: true,
		capabilities:    core.Capabilities{ToolCalls: true, InlineToolLoop: true},
		script: func(call int, req core.Request) []core.Event {
			if call == 0 && (!req.Ephemeral || len(req.Tools) != 0) {
				t.Errorf("soft-threshold compaction exposed tools on the live provider: ephemeral=%v, tools=%d", req.Ephemeral, len(req.Tools))
			}
			return []core.Event{{Type: core.EventTextDelta, Text: "reply"}}
		},
	}
	e := NewEngine(provider, nil)
	e.SetCompaction(1000, DefaultCompactionConfig())
	stream, err := e.Stream(context.Background(), core.Request{
		Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}},
		Messages: []core.Message{core.UserText(strings.Repeat("s", 3600)), core.AssistantText("answer"), core.UserText("continue")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)
	if len(provider.calls) != 2 || provider.calls[1].Ephemeral || len(provider.calls[1].Tools) != 1 {
		t.Fatalf("want isolated helper followed by a normal turn with tools, got %d calls", len(provider.calls))
	}
}

func TestSoftCompactionToolCallRejectsBrief(t *testing.T) {
	for _, event := range []core.Event{
		{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "tool", Name: "dummy"}},
		{Type: core.EventDiscoveryCall, DiscoveryCall: &core.ToolDiscoveryCall{ID: "discovery"}},
		{Type: core.EventToolActivity, ToolActivity: &core.ToolActivity{ID: "hosted-search"}},
	} {
		t.Run(string(event.Type), func(t *testing.T) {
			provider := &fakeProvider{script: func(_ int, req core.Request) []core.Event {
				if req.Ephemeral {
					return []core.Event{{Type: core.EventTextDelta, Text: "isolated brief"}}
				}
				if core.MessageText(req.Messages[len(req.Messages)-1]) == ContextContinuationBriefPrompt {
					return []core.Event{{Type: core.EventReasoningDelta, ReasoningKind: core.ReasoningKindSummary, Text: "I should use a tool."}, event}
				}
				return []core.Event{{Type: core.EventTextDelta, Text: "resumed"}}
			}}
			e := NewEngine(provider, nil)
			e.SetCompaction(1000, DefaultCompactionConfig())
			var summary string
			e.SetAssistantSnapshotCallback(func(_ context.Context, _ int, _ core.Message) error {
				t.Error("internal brief was published as an assistant snapshot")
				return nil
			})
			e.SetCompactionCallback(func(_ context.Context, result *CompactionResult) error {
				summary = result.Summary
				return nil
			})
			stream, err := e.Stream(context.Background(), core.Request{
				Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}},
				Messages: []core.Message{core.UserText(strings.Repeat("s", 3600)), core.AssistantText("answer"), core.UserText("continue")},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			drainStream(t, stream)
			if len(provider.calls) != 3 || provider.calls[0].Ephemeral || !provider.calls[1].Ephemeral || !strings.Contains(summary, "isolated brief") || strings.Contains(summary, "I should use a tool") {
				t.Fatalf("soft brief did not fall back: calls=%d, summary=%.120q", len(provider.calls), summary)
			}
		})
	}
}

// On its last turn the model has to answer without tools. That doesn't apply to
// a brief that it writes first.
func TestSoftCompactionBeforeLastAnswer(t *testing.T) {
	provider := &fakeProvider{script: func(call int, _ core.Request) []core.Event {
		if call == 0 {
			return []core.Event{{Type: core.EventToolCall, Tool: &core.ToolCall{ID: "call", Name: "dummy", Arguments: json.RawMessage(`{}`)}}}
		}
		return []core.Event{{Type: core.EventTextDelta, Text: "text"}}
	}}
	registry := NewToolRegistry()
	registry.Register(&mockTool{name: "dummy", result: strings.Repeat("s", 2600)})
	e := NewEngine(provider, registry)
	config := DefaultCompactionConfig()
	config.SoftThresholdRatio, config.HardThresholdRatio = .5, .95
	e.SetCompaction(1000, config)
	lastChoice := core.ToolChoice{Mode: core.ToolChoiceName, Name: "dummy"}
	stream, err := e.Stream(context.Background(), core.Request{
		Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}}, MaxTurns: 2, LastTurnToolChoice: &lastChoice,
		Messages: []core.Message{core.UserText("question")},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)
	if len(provider.calls) < 3 {
		t.Fatalf("got %d calls, want one with a tool, a brief and an answer", len(provider.calls))
	}
	last := func(req core.Request) string { return core.MessageText(req.Messages[len(req.Messages)-1]) }
	if brief := provider.calls[1]; last(brief) != ContextContinuationBriefPrompt || brief.ToolChoice == lastChoice {
		t.Errorf("brief asked for with tool choice %+v and %q", brief.ToolChoice, last(brief))
	}
	if answer := provider.calls[2]; last(answer) != stopSearchToolHint || answer.ToolChoice != lastChoice {
		t.Errorf("answer asked for with tool choice %+v and %q", answer.ToolChoice, last(answer))
	}
}

func TestSoftCompactionKeepsNoteForThisRequest(t *testing.T) {
	provider := &fakeProvider{script: func(int, core.Request) []core.Event {
		return []core.Event{{Type: core.EventTextDelta, Text: "text"}}
	}}
	e := NewEngine(provider, nil)
	e.SetCompaction(1000, DefaultCompactionConfig())
	stream, err := e.Stream(context.Background(), core.Request{
		Model: "m", Tools: []core.ToolSpec{{Name: "dummy"}},
		Messages: []core.Message{
			core.UserText(strings.Repeat("s", 3600)), core.AssistantText("answer"), core.UserText("continue"),
			core.RequestOnlyText(core.RoleDeveloper, "The server didn't start."),
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	drainStream(t, stream)
	if len(provider.calls) != 2 {
		t.Fatalf("got %d calls, want a brief and an answer", len(provider.calls))
	}
	messages := provider.calls[1].Messages
	if got := core.MessageText(messages[len(messages)-1]); got != "The server didn't start." {
		t.Errorf("the model was told %q last", got)
	}
}
