package engine

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// The layouts are what native sessions had counted when the version before
// 2026-12-23 saved them.
func TestEarlierPrefixes(t *testing.T) {
	texts := func(messages []core.Message) []string {
		var out []string
		for _, message := range messages {
			out = append(out, core.MessageText(message))
		}
		return out
	}
	platform := core.DeveloperText("platform")
	skill := core.RequestOnlyText(core.RoleDeveloper, "skill")
	messages := []core.Message{core.SystemText("system"), platform, skill, core.UserText("one"), core.AssistantText("answer"), core.UserText("two"), core.AssistantText("answer"), core.UserText("next")}
	current := core.TurnContext{Terminal: "terminal", Plan: "plan", PlanGuidance: "guidance"}
	for name, sent := range map[string][]string{
		"skill":                        {"system", "platform", "skill", "one"},
		"guidance":                     {"system", "platform", "skill", "guidance", "one"},
		"active plan":                  {"system", "platform", "skill", "plan\n\nguidance", "one", "answer", "two"},
		"terminal":                     {"system", "platform", "skill", "terminal", "one", "answer", "two"},
		"terminal and guidance":        {"system", "platform", "skill", "terminal", "guidance", "one", "answer", "two"},
		"compacted":                    {"system", "platform", "skill", "one", "answer", "plan\n\nguidance", "two"},
		"compacted without the skill":  {"system", "platform", "one", "answer", "terminal", "plan", "two"},
		"compacted, and nothing added": {"system", "platform", "one", "answer", "two"},
	} {
		if !slices.ContainsFunc(earlierPrefixes(messages, current, len(sent)), func(prefix []core.Message) bool { return slices.Equal(texts(prefix), sent) }) {
			t.Errorf("%s: %q isn't recognized", name, sent)
		}
	}
	if got := texts(messages); !slices.Equal(got, []string{"system", "platform", "skill", "one", "answer", "two", "answer", "next"}) {
		t.Fatalf("messages changed: %q", got)
	}
	for _, n := range []int{0, 1, 100} {
		for _, prefix := range earlierPrefixes(messages, current, n) {
			if len(prefix) != n {
				t.Errorf("got %d messages, want %d", len(prefix), n)
			}
		}
	}
}
