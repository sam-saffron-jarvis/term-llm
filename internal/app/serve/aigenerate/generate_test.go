package aigenerate

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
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
// subprocess or connection.
type scripted struct {
	events []core.Event
	err    error
	closed bool
}

func (p *scripted) Name() string                    { return "scripted" }
func (p *scripted) Credential() string              { return "none" }
func (p *scripted) Capabilities() core.Capabilities { return core.Capabilities{} }
func (p *scripted) Close() error                    { p.closed = true; return nil }
func (p *scripted) Stream(context.Context, core.Request) (core.Stream, error) {
	return &sliceStream{events: p.events}, p.err
}

type sliceStream struct{ events []core.Event }

func (s *sliceStream) Close() error { return nil }
func (s *sliceStream) Recv() (core.Event, error) {
	if len(s.events) == 0 {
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
