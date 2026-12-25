package engine

import (
	"context"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunLoopCompactionSummarizesWithOldPromptAndPublishesNewPromptToNextTurn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		nextPrompt string
	}{
		{name: "new_text", nextPrompt: "NEW_PROMPT_V2"},
		{name: "empty", nextPrompt: ""},
		{name: "whitespace", nextPrompt: "  \t\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useTestInputLimit(t, "fake", "compact-window", 100)
			provider := &fakeProvider{script: func(call int, req core.Request) []core.Event {
				last := ""
				if len(req.Messages) > 0 {
					last = core.CollectTextParts(req.Messages[len(req.Messages)-1].Parts)
				}
				if strings.Contains(last, CompactionPrompt) {
					return []core.Event{
						{Type: core.EventTextDelta, Text: "brief summary"},
						{Type: core.EventUsage, Use: &core.Usage{InputTokens: 20, OutputTokens: 5}},
					}
				}
				return []core.Event{
					{Type: core.EventTextDelta, Text: "continued"},
					{Type: core.EventUsage, Use: &core.Usage{InputTokens: 10, OutputTokens: 2}},
				}
			}}
			e := NewEngine(provider, nil)
			e.ConfigureContextManagement(provider, "fake", "compact-window", true)
			e.SetCompactionCallback(func(_ context.Context, result *CompactionResult) error {
				result.SetSystemPrompt(tc.nextPrompt)
				return nil
			})

			stream, err := e.Stream(context.Background(), core.Request{
				Model: "compact-window",
				Messages: []core.Message{
					core.SystemText("OLD_PROMPT_V1"),
					core.UserText(strings.Repeat("old conversation history ", 120)),
					core.AssistantText("previous answer"),
					core.UserText("follow up"),
				},
				Tools: []core.ToolSpec{{Name: "dummy", Schema: map[string]any{"type": "object"}}},
			})
			must.NoErr(t, err, "Stream() error")
			defer stream.Close()
			drainStream(t, stream)

			if len(provider.calls) < 2 {
				t.Fatalf("expected at least summarizer + resumed turn, got %d calls", len(provider.calls))
			}
			// Summarizer call must see OLD_PROMPT_V1.
			sumReq := provider.calls[0]
			if len(sumReq.Messages) == 0 || sumReq.Messages[0].Role != core.RoleSystem || core.CollectTextParts(sumReq.Messages[0].Parts) != "OLD_PROMPT_V1" {
				t.Fatalf("summarizer saw messages[0]=%+v, want OLD_PROMPT_V1", sumReq.Messages[0])
			}
			// Next turn in the same active loop must see tc.nextPrompt verbatim.
			nextReq := provider.calls[len(provider.calls)-1]
			if tc.nextPrompt == "" {
				if len(nextReq.Messages) > 0 && nextReq.Messages[0].Role == core.RoleSystem {
					t.Fatalf("expected no leading system message for empty prompt, got %+v", nextReq.Messages[0])
				}
			} else {
				if len(nextReq.Messages) == 0 || nextReq.Messages[0].Role != core.RoleSystem || core.CollectTextParts(nextReq.Messages[0].Parts) != tc.nextPrompt {
					t.Fatalf("resumed turn messages[0]=%+v, want exact system %q", nextReq.Messages[0], tc.nextPrompt)
				}
			}
		})
	}
}
