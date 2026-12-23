package core

import (
	"slices"
	"testing"
)

func toolExchange(id string) []Message {
	return []Message{
		{Role: RoleAssistant, Parts: []Part{{Type: PartToolCall, ToolCall: &ToolCall{ID: id, Name: "tool"}}}},
		{Role: RoleTool, Parts: []Part{{Type: PartToolResult, ToolResult: &ToolResult{ID: id, Name: "tool", Content: id}}}},
	}
}

// outline names each message by its text or tool call.
func outline(messages []Message) []string {
	var out []string
	for _, message := range messages {
		name := MessageText(message)
		for _, part := range message.Parts {
			switch {
			case part.ToolCall != nil:
				name = "call " + part.ToolCall.ID
			case part.ToolResult != nil:
				name = "result " + part.ToolResult.ID
			}
		}
		out = append(out, name)
	}
	return out
}

func TestSentTurnContextPlacesNewsOnce(t *testing.T) {
	const (
		first = "first"
		next  = "next"
	)
	var sent SentTurnContext
	var history []Message
	step := func(name string, current TurnContext, added []Message, want ...string) {
		t.Helper()
		history = append(history, added...)
		if got := outline(sent.Insert("session", history, current, false)); !slices.Equal(got, want) {
			t.Fatalf("%s:\n got  %q\n want %q", name, got, want)
		}
	}
	jira := TurnContext{Discovery: "jira"}
	both := TurnContext{Discovery: "jira, browser"}

	step("new chat", jira, []Message{SystemText("system"), UserText(first)}, "system", "jira", first)
	step("nothing new", jira, toolExchange("one"), "system", "jira", first, "call one", "result one")
	step("server added during a turn", both, toolExchange("two"),
		"system", "jira", first, "call one", "result one", "call two", "result two", "jira, browser")
	step("turn goes on", both, toolExchange("three"),
		"system", "jira", first, "call one", "result one", "call two", "result two", "jira, browser", "call three", "result three")
	step("next message", both, []Message{AssistantText("done"), UserText(next)},
		"system", "jira", first, "call one", "result one", "call two", "result two", "jira, browser", "call three", "result three", "done", next)

	history = append(slices.Clone(history[:2]), append(toolExchange("one"), history[len(history)-2:]...)...)
	step("result it followed is gone", both, nil,
		"system", "jira", first, "call one", "result one", "done", "jira, browser", next)
	step("servers removed", TurnContext{}, toolExchange("four"),
		"system", "jira", first, "call one", "result one", "done", "jira, browser", next, "call four", "result four", withdrawn.Discovery)
	step("still removed", TurnContext{}, toolExchange("five"),
		"system", "jira", first, "call one", "result one", "done", "jira, browser", next, "call four", "result four", withdrawn.Discovery, "call five", "result five")
}

func TestSentTurnContextWithoutUserMessage(t *testing.T) {
	var sent SentTurnContext
	got := outline(sent.Insert("session", []Message{SystemText("system"), AssistantText("answer")}, TurnContext{Scripts: "scripts"}, false))
	if want := []string{"scripts", "system", "answer"}; !slices.Equal(got, want) {
		t.Fatalf("messages = %q, want %q", got, want)
	}
}

// The model must learn that something it was told no longer applies. A plan
// that ended needs no notice: the model ended it.
func TestSentTurnContextWithdrawsWhatEnded(t *testing.T) {
	var sent SentTurnContext
	history := []Message{UserText("first")}
	first := outline(sent.Insert("session", history, TurnContext{Terminal: "terminal", Plan: "plan", PlanGuidance: "guidance"}, false))
	if want := []string{"terminal", "plan", "guidance", "first"}; !slices.Equal(first, want) {
		t.Fatalf("messages = %q, want %q", first, want)
	}
	for i, news := range [][]string{{withdrawn.Terminal, withdrawn.PlanGuidance}, nil} {
		history = append(history, AssistantText("ok"), UserText("next"))
		want := append(append(append(slices.Clone(first), "ok"), news...), "next")
		if first = outline(sent.Insert("session", history, TurnContext{}, false)); !slices.Equal(first, want) {
			t.Fatalf("message %d:\n got  %q\n want %q", i+2, first, want)
		}
	}
}
