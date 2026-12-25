package clibin

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func streamError(t *testing.T, p *ClaudeBinProvider, req core.Request) error {
	t.Helper()
	stream, err := p.Stream(context.Background(), req)
	must.NoErr(t, err)
	defer stream.Close()
	for {
		event, err := stream.Recv()
		if event.Err != nil {
			return event.Err
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func condensable(messages ...core.Message) core.Request {
	return core.Request{Messages: messages, ProviderConversation: &core.ProviderConversation{Messages: messages, CanCondense: true}}
}

func toolHistory(resultBytes int) []core.Message {
	return []core.Message{
		core.UserText("task"), assistantToolCall("c", "read_file", `{}`),
		core.ToolResultMessage("c", "read_file", strings.Repeat("r", resultBytes), nil), core.UserText("go on"),
	}
}

func TestClaudeOversizedReplayIsHeldBack(t *testing.T) {
	for _, tt := range []struct {
		name         string
		window       int // Known window; 0 leaves it unknown.
		bytes        int
		noCondense   bool
		wantBudget   int
		selector     string
		wantLaunches int
	}{
		{name: "over half of an unknown window", bytes: 1_100_000, wantBudget: 500_000},
		{name: "under half of an unknown window", bytes: 900_000, wantLaunches: 1},
		{name: "over half of a known window", window: 200_000, selector: "sonnet", bytes: 250_000, wantBudget: 100_000},
		{name: "window of another model", window: 200_000, selector: "opus", bytes: 250_000, wantLaunches: 1},
		{name: "caller cannot condense", bytes: 1_100_000, noCondense: true, wantLaunches: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newClaudeContinuationHarness(t, "s")
			launches, run := 0, h.provider.commandRunner
			h.provider.commandRunner = func(ctx context.Context, args []string, effort, prompt, dir string, debug bool, send eventSender, ephemeral, bridge bool) error {
				launches++
				return run(ctx, args, effort, prompt, dir, debug, send, ephemeral, bridge)
			}
			h.provider.contextReport = claudeContextReport{selector: tt.selector, window: tt.window}
			h.provider.ResetConversation() // The window outlives the session it came from.
			req := condensable(toolHistory(tt.bytes)...)
			req.ProviderConversation.CanCondense = !tt.noCondense
			err := streamError(t, h.provider, req)
			var tooLarge *core.HistoryTooLargeError
			if errors.As(err, &tooLarge) != (tt.wantBudget > 0) || (tooLarge != nil && (tooLarge.Budget != tt.wantBudget || tooLarge.Cause != nil)) {
				t.Fatalf("error = %#v, want budget %d", err, tt.wantBudget)
			}
			if launches != tt.wantLaunches {
				t.Fatalf("launches = %d, want %d", launches, tt.wantLaunches)
			}
		})
	}
}

// A resumed session sends only new messages, so its history is never held back.
func TestClaudeResumeIsNotHeldBack(t *testing.T) {
	h := newClaudeContinuationHarness(t, "s")
	h.turn(t, core.UserText("task"))
	messages := append(toolHistory(1_100_000), core.UserText("next"))
	h.request(t, condensable(messages...))
	if !h.resumed() {
		t.Fatal("turn did not resume")
	}
}

func TestClaudeTooLongRejectionAsksForCondensedHistory(t *testing.T) {
	for _, tt := range []struct {
		name, message string
		resumed       bool
		wantBudget    int
	}{
		{"names its limit", "claude API error: Prompt is too long · the request is ~1164632 tokens (limit 1000000)", false, 500_000},
		{"no limit", "claude API error: Prompt is too long", false, 100_000},
		{"resumed session", "claude API error: Prompt is too long · the request is ~250000 tokens (limit 200000)", true, 100_000},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newClaudeContinuationHarness(t, "s")
			messages := []core.Message{core.UserText("task")}
			if tt.resumed {
				h.turn(t, messages...)
				messages = append(messages, core.AssistantText("ok"), core.UserText("next"))
			}
			launches, cause := 0, errors.New(tt.message)
			h.provider.commandRunner = func(context.Context, []string, string, string, string, bool, eventSender, bool, bool) error {
				launches++
				return cause
			}
			err := streamError(t, h.provider, condensable(messages...))
			var tooLarge *core.HistoryTooLargeError
			if !errors.As(err, &tooLarge) || tooLarge.Budget != tt.wantBudget || !errors.Is(err, cause) || err.Error() != tt.message {
				t.Fatalf("error = %#v, want budget %d", err, tt.wantBudget)
			}
			if launches != 1 || h.provider.sessionID != "" {
				t.Fatalf("launches = %d, session = %q; want one launch and no session", launches, h.provider.sessionID)
			}
		})
	}
}

// Standalone requests have no history to condense, so they get one retry with
// shorter tool results, but never when that could repeat tool work.
func TestClaudeStandaloneTooLongRetry(t *testing.T) {
	for _, tt := range []struct {
		name         string
		bytes        int
		tools        []core.ToolSpec
		wantLaunches int
	}{
		{"shorter prompt", 50_000, nil, 2},
		{"nothing to shorten", 100, nil, 1},
		{"tools could have run", 50_000, []core.ToolSpec{{Name: "dummy"}}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := NewClaudeBinProvider("sonnet", nil)
			var prompts []string
			p.commandRunner = func(_ context.Context, _ []string, _, prompt, _ string, _ bool, _ eventSender, _, _ bool) error {
				prompts = append(prompts, prompt)
				return errors.New("claude API error: Prompt is too long")
			}
			err := streamError(t, p, core.Request{Ephemeral: true, Messages: toolHistory(tt.bytes), Tools: tt.tools})
			if err == nil || !isPromptTooLong(err) || len(prompts) != tt.wantLaunches {
				t.Fatalf("launches = %d, err = %v; want %d launches", len(prompts), err, tt.wantLaunches)
			}
			if len(prompts) == 2 && len(prompts[1]) >= len(prompts[0]) {
				t.Fatal("retry was not shorter")
			}
		})
	}
}
