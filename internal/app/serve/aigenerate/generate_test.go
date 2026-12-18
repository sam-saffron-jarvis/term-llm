package aigenerate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
)

func validRequest() Request {
	return Request{Model: "fast", Instructions: "Rewrite as YAML.", Input: "name: x"}
}

func TestRequestValidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*Request)
	}{
		{"other model", func(r *Request) { r.Model = "openai:gpt-5" }},
		{"provider model", func(r *Request) { r.Model = "debug:fast" }},
		{"no instructions", func(r *Request) { r.Instructions = " " }},
		{"no input", func(r *Request) { r.Input = "" }},
		{"large input", func(r *Request) { r.Input = strings.Repeat("x", maxInputBytes+1) }},
		{"large instructions", func(r *Request) { r.Instructions = strings.Repeat("x", maxInstructionBytes+1) }},
		{"negative output", func(r *Request) { r.MaxOutputTokens = -1 }},
		{"large output", func(r *Request) { r.MaxOutputTokens = maxOutputTokens + 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := validRequest()
			tc.mutate(&req)
			if err := req.Validate(); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Validate() = %v", err)
			}
		})
	}
	req := validRequest()
	req.Model = "" // omitted means fast
	if err := req.Validate(); err != nil || req.MaxOutputTokens != defaultMaxOutputTokens {
		t.Fatalf("valid request = %+v, %v", req, err)
	}
}

// scripted replays events and records Close, like a provider holding a
// subprocess or connection. A non-nil end replaces the final io.EOF.
type scripted struct {
	events []core.Event
	err    error
	end    error
	closed bool
}

func (p *scripted) Name() string                    { return "scripted" }
func (p *scripted) Credential() string              { return "none" }
func (p *scripted) Capabilities() core.Capabilities { return core.Capabilities{} }
func (p *scripted) Close() error                    { p.closed = true; return nil }
func (p *scripted) Stream(context.Context, core.Request) (core.Stream, error) {
	return &sliceStream{events: p.events, end: p.end}, p.err
}

type sliceStream struct {
	events []core.Event
	end    error
}

func (s *sliceStream) Close() error { return nil }
func (s *sliceStream) Recv() (core.Event, error) {
	if len(s.events) == 0 {
		if s.end != nil {
			return core.Event{}, s.end
		}
		return core.Event{}, io.EOF
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}

func TestGenerateRejectsTruncationAndProviderTools(t *testing.T) {
	text := core.Event{Type: core.EventTextDelta, Text: "partial"}
	done := func(reason string) core.Event { return core.Event{Type: core.EventDone, TerminationReason: reason} }
	for _, tc := range []struct {
		event core.Event
		want  error
	}{
		{done("stop"), nil},
		{done("end_turn"), nil},
		{done("length"), ErrTruncated},
		{done("max_tokens"), ErrTruncated},
		{done("MAX_TOKENS"), ErrTruncated},
		{done("incomplete"), ErrTruncated},
		{core.Event{Type: core.EventToolActivity}, ErrFailed},
		{core.Event{Type: core.EventDiscoveryCall}, ErrFailed},
		{core.Event{Type: core.EventImageGenerated}, ErrFailed},
	} {
		got, err := Generate(context.Background(), &scripted{events: []core.Event{text, tc.event}}, validRequest())
		if !errors.Is(err, tc.want) || (err == nil) != (got == "partial") {
			t.Fatalf("%s %q = %q, %v", tc.event.Type, tc.event.TerminationReason, got, err)
		}
	}
}

// Responses and OpenAI-compatible providers report an exhausted output budget
// as a typed stream error rather than a Done termination reason.
func TestGenerateMapsProviderOutputLimitErrors(t *testing.T) {
	responsesLimit := &corestream.ResponsesIncompleteError{Reason: "max_output_tokens"}
	compatLimit := &opencompat.OutputLimitError{Provider: "deepseek-secret", Limit: 2048}
	partial := []core.Event{{Type: core.EventTextDelta, Text: "partial"}}
	for _, tc := range []struct {
		name     string
		provider *scripted
		want     error
	}{
		{"responses max_output_tokens", &scripted{events: partial, end: responsesLimit}, ErrTruncated},
		{"wrapped responses", &scripted{events: partial, end: fmt.Errorf("Responses SSE: %w", responsesLimit)}, ErrTruncated},
		{"compat output limit", &scripted{events: partial, end: compatLimit}, ErrTruncated},
		{"wrapped compat", &scripted{events: partial, end: fmt.Errorf("stream: %w", compatLimit)}, ErrTruncated},
		{"compat limit opening the stream", &scripted{err: compatLimit}, ErrTruncated},
		{"other incomplete reason", &scripted{events: partial, end: &corestream.ResponsesIncompleteError{Reason: "content_filter"}}, ErrFailed},
		{"incomplete without reason", &scripted{events: partial, end: &corestream.ResponsesIncompleteError{}}, ErrFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := Generate(context.Background(), tc.provider, validRequest())
			if !errors.Is(err, tc.want) || got != "" {
				t.Fatalf("Generate() = %q, %v; want %v", got, err, tc.want)
			}
			if tc.want == ErrTruncated && err.Error() != ErrTruncated.Error() {
				t.Fatalf("truncation error reveals provider detail: %v", err)
			}
		})
	}

	// A cancelled or expired request keeps its context semantics.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Generate(cancelled, &scripted{events: partial, end: compatLimit}, validRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v", err)
	}
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	if _, err := Generate(expired, &scripted{events: partial, end: responsesLimit}, validRequest()); !errors.Is(err, ErrTimeout) {
		t.Fatalf("expired = %v", err)
	}
}

func TestGenerateSendsOneIsolatedToolFreeTurn(t *testing.T) {
	provider := mockprovider.NewMockProvider("fake").AddTextResponse("name: x\n")
	req := validRequest()
	req.MaxOutputTokens = 300
	text, err := Generate(context.Background(), provider, req)
	if err != nil || text != "name: x\n" {
		t.Fatalf("Generate() = %q, %v", text, err)
	}
	sent := provider.RecordedRequests()
	if len(sent) != 1 {
		t.Fatalf("requests = %d", len(sent))
	}
	got := sent[0]
	if !got.Ephemeral || got.Tools != nil || got.Search || got.MaxTurns != 1 || got.MaxOutputTokens != 300 || got.SessionID != "" || got.Persistent != nil || got.Resume != nil {
		t.Fatalf("request is not an isolated tool-free turn: %+v", got)
	}
	if len(got.Messages) != 2 || got.Messages[0].Role != core.RoleSystem || got.Messages[1].Role != core.RoleUser ||
		core.MessageText(got.Messages[0]) != req.Instructions || core.MessageText(got.Messages[1]) != req.Input {
		t.Fatalf("messages = %+v", got.Messages)
	}
}

func TestGenerateFailures(t *testing.T) {
	toolCall := mockprovider.NewMockProvider("fake").AddToolCall("call", "shell", map[string]string{"command": "id"})
	if _, err := Generate(context.Background(), toolCall, validRequest()); !errors.Is(err, ErrFailed) {
		t.Fatalf("tool call = %v", err)
	}
	failing := mockprovider.NewMockProvider("fake").AddError(errors.New("401 key sk-secret"))
	if _, err := Generate(context.Background(), failing, validRequest()); !errors.Is(err, ErrFailed) {
		t.Fatalf("provider error = %v", err)
	}
	huge := mockprovider.NewMockProvider("fake").AddTextResponse(strings.Repeat("x", maxOutputBytes+1))
	if _, err := Generate(context.Background(), huge, validRequest()); !errors.Is(err, ErrFailed) {
		t.Fatalf("oversized output = %v", err)
	}
	slow := mockprovider.NewMockProvider("fake").AddTurn(mockprovider.MockTurn{Text: "late", Delay: time.Minute})
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(10*time.Millisecond, cancel)
	if _, err := Generate(ctx, slow, validRequest()); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled = %v", err)
	}
}

func TestNewFastProviderNeverFallsBackToTheNormalModel(t *testing.T) {
	if _, _, err := NewFastProvider(nil); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("nil config = %v", err)
	}
	cfg := &config.Config{DefaultProvider: "debug", Providers: map[string]config.ProviderConfig{"debug": {Model: "expensive"}}}
	if _, _, err := NewFastProvider(cfg); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("no fast model = %v", err)
	}
	cfg.Providers["debug"] = config.ProviderConfig{Model: "expensive", FastModel: "cheap"}
	provider, model, err := NewFastProvider(cfg)
	if err != nil || provider == nil || model != "debug:cheap" {
		t.Fatalf("fast provider = %v, %q, %v", provider, model, err)
	}
}
