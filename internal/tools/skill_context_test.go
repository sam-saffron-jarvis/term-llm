package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/testutil"
)

const inlineSkillManifest = `---
name: computer-use
description: Inline fixture
context: fork
allowed-tools: []
code-mode:
  module: js/index.mjs
  files: [js/index.mjs]
---
Computer instructions; keep $ARGUMENTS[0] literal.
`

func inlineSkillTool(t *testing.T) *ActivateSkillTool {
	t.Helper()
	return NewActivateSkillTool(toolTestSkillRegistry(t, map[string]string{
		"computer-use": inlineSkillManifest,
	}), nil)
}

func inlineContext(t *testing.T, tool *ActivateSkillTool, sessionID string, messages []core.Message) []core.Message {
	t.Helper()
	req := core.Request{SessionID: sessionID, Messages: messages}
	if err := tool.PrepareRequestContext(context.Background(), &req); err != nil {
		t.Fatal(err)
	}
	return req.Messages
}

func inlineBodyCount(messages []core.Message) int {
	count := 0
	for _, message := range messages {
		count += strings.Count(core.MessageText(message)+core.CollectToolResultText(message.Parts), "Computer instructions;")
	}
	return count
}

func TestInlineSkillPreloadRestoresContextWithoutRepeatedAdmission(t *testing.T) {
	tool := inlineSkillTool(t)
	admissions, policyChanges := 0, 0
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error { admissions++; return nil })
	tool.SetOnActivated(func([]string, bool) { policyChanges++ })
	original := []core.Message{core.UserText("Take a screenshot using /computer-use, then /computer-use again.")}
	before := append([]core.Message(nil), original...)
	first := inlineContext(t, tool, "one", original)
	if admissions != 1 || policyChanges != 0 || inlineBodyCount(first) != 1 {
		t.Fatalf("first preload: admissions=%d policy=%d messages=%+v", admissions, policyChanges, first)
	}
	if !reflect.DeepEqual(original, before) || !reflect.DeepEqual(first[1:], original) {
		t.Fatal("preload changed the original user message")
	}
	if first[0].Role != core.RoleDeveloper {
		t.Fatal("inline instructions manufactured another user task")
	}
	if !strings.Contains(core.MessageText(first[0]), "$ARGUMENTS[0]") ||
		strings.Contains(core.MessageText(first[0]), "Invocation arguments") {
		t.Fatal("inline preload expanded arguments or invoked a fork skill")
	}
	// The request-only body is not in durable history: restore it even when
	// the next user message contains no reference at all.
	second := inlineContext(t, tool, "one", []core.Message{core.UserText("Continue.")})
	if admissions != 1 || inlineBodyCount(second) != 1 {
		t.Fatalf("lost cached instructions: admissions=%d messages=%+v", admissions, second)
	}
	repeated := inlineContext(t, tool, "one", original)
	if admissions != 1 || inlineBodyCount(repeated) != 1 {
		t.Fatalf("repeated reference reactivated: admissions=%d messages=%+v", admissions, repeated)
	}
	// If the caller does retain the request-only message, don't duplicate it.
	retained := inlineContext(t, tool, "one", first)
	if inlineBodyCount(retained) != 1 || admissions != 1 {
		t.Fatal("duplicated retained instruction context")
	}
	other := inlineContext(t, tool, "two", []core.Message{core.UserText("Continue.")})
	if inlineBodyCount(other) != 0 {
		t.Fatal("instructions leaked into another session")
	}
	inlineContext(t, tool, "two", original)
	if admissions != 2 {
		t.Fatal("another session did not independently activate")
	}
}

func TestInlineSkillExplicitReloadAlwaysRunsAndMarksCache(t *testing.T) {
	tool := inlineSkillTool(t)
	admissions, policyChanges := 0, 0
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error { admissions++; return nil })
	tool.SetOnActivated(func([]string, bool) { policyChanges++ })
	ctx := core.ContextWithSessionID(context.Background(), "one")
	args := json.RawMessage(`{"name":"computer-use","prompt":"reload context"}`)
	for i := 0; i < 2; i++ {
		out, err := tool.Execute(ctx, args)
		if err != nil || !strings.Contains(out.Content, "**Task context:** reload context") {
			t.Fatalf("explicit activation: output=%+v err=%v", out, err)
		}
		messages := []core.Message{
			core.ToolResultMessage("activation", ActivateSkillToolName, out.Content, nil),
			core.UserText("Use /computer-use again."),
		}
		got := inlineContext(t, tool, "one", messages)
		if len(got) != len(messages) || inlineBodyCount(got) != 1 {
			t.Fatal("explicit tool response was duplicated by automatic loading")
		}
	}
	if admissions != 2 || policyChanges != 2 {
		t.Fatalf("explicit reload was suppressed: admissions=%d policy=%d", admissions, policyChanges)
	}
	inlineContext(t, tool, "one", []core.Message{core.UserText("Please use /computer-use.")})
	out, err := tool.Execute(ctx, args)
	if err != nil || !strings.Contains(out.Content, "Computer instructions;") || admissions != 3 {
		t.Fatalf("explicit reload after auto reference: output=%+v err=%v admissions=%d", out, err, admissions)
	}
}

func TestInlineSkillFailuresStayRetryable(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		name := "auto"
		if explicit {
			name = "explicit"
		}
		t.Run(name, func(t *testing.T) {
			tool := inlineSkillTool(t)
			attempts := 0
			tool.SetOnCodeModuleActivated(func(*skills.Activation) error {
				attempts++
				if attempts == 1 {
					return errors.New("admission failed")
				}
				return nil
			})
			original := []core.Message{core.UserText("Use /computer-use.")}
			if explicit {
				_, err := tool.Execute(core.ContextWithSessionID(context.Background(), "one"), json.RawMessage(`{"name":"computer-use"}`))
				if err == nil {
					t.Fatal("explicit admission failure was swallowed")
				}
			} else if got := inlineContext(t, tool, "one", original); !reflect.DeepEqual(got, original) {
				t.Fatal("failed preload injected instructions")
			}
			got := inlineContext(t, tool, "one", original)
			if attempts != 2 || inlineBodyCount(got) != 1 {
				t.Fatalf("failure marked cache: attempts=%d messages=%+v", attempts, got)
			}
		})
	}
}

func TestInlineSkillCompactionAndSessionReset(t *testing.T) {
	tool := inlineSkillTool(t)
	admissions := 0
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error { admissions++; return nil })
	original := []core.Message{core.UserText("Use /computer-use.")}
	for _, sessionID := range []string{"one", "two", ""} {
		inlineContext(t, tool, sessionID, original)
	}
	eng := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	if err := eng.Tools().Register(tool); err != nil {
		t.Fatal(err)
	}
	compacted := append([]core.Message{compactionSummary("One.")}, original...)
	if got := inlineContext(t, tool, "one", compacted); inlineBodyCount(got) != 1 || admissions != 3 {
		t.Fatalf("the skill the user asked for before the compaction: admissions=%d messages=%q", admissions, testutil.MessageTexts(got))
	}
	compacted = []core.Message{compactionSummary("Two."), core.UserText("Continue.")}
	if got := inlineContext(t, tool, "one", compacted); inlineBodyCount(got) != 0 {
		t.Fatal("compaction retained pre-boundary context")
	}
	inlineContext(t, tool, "one", append(compacted, core.AssistantText("Done."), original[0]))
	inlineContext(t, tool, "two", original)
	if admissions != 4 {
		t.Fatalf("compaction reset wrong session: admissions=%d", admissions)
	}
	eng.ResetSessionState("two")
	eng.ResetSessionState("")
	inlineContext(t, tool, "two", original)
	inlineContext(t, tool, "", original)
	if admissions != 6 {
		t.Fatalf("out-of-band reset did not clear cache: admissions=%d", admissions)
	}
}

func TestInlineSkillPreloadBypassesInvocationGatesButNotLeadingCommands(t *testing.T) {
	tool := NewActivateSkillTool(toolTestSkillRegistry(t, map[string]string{
		"computer-use": strings.Replace(inlineSkillManifest, "context: fork", "context: fork\nuser-invocable: false\ndisable-model-invocation: true", 1),
	}), nil)
	admissions := 0
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error { admissions++; return nil })
	for _, text := range []string{"/computer-use args", "  /computer-use args", "Use /missing.", "See /computer-use/path", "Use x/computer-use"} {
		messages := []core.Message{core.UserText(text)}
		if got := inlineContext(t, tool, "one", messages); !reflect.DeepEqual(got, messages) {
			t.Fatalf("unexpected preload for %q", text)
		}
	}
	got := inlineContext(t, tool, "one", []core.Message{core.UserText("Use /computer-use.")})
	if admissions != 1 || inlineBodyCount(got) != 1 {
		t.Fatalf("explicit inline reference did not bypass invocation gates: %+v", got)
	}
}

func TestInlineSkillBlankSessionsDoNotInheritInstructions(t *testing.T) {
	for _, sessionID := range []string{"", " "} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("session=%q/explicit=%t", sessionID, explicit), func(t *testing.T) {
				tool := inlineSkillTool(t)
				tool.SetOnCodeModuleActivated(func(*skills.Activation) error { return nil })
				if explicit {
					_, err := tool.Execute(core.ContextWithSessionID(context.Background(), sessionID), json.RawMessage(`{"name":"computer-use"}`))
					if err != nil {
						t.Fatal(err)
					}
				} else {
					first := inlineContext(t, tool, sessionID, []core.Message{core.UserText("Please use /computer-use.")})
					if inlineBodyCount(first) != 1 {
						t.Fatal("one-shot request did not load its referenced skill")
					}
				}
				next := []core.Message{core.UserText("An unrelated one-shot task.")}
				if got := inlineContext(t, tool, sessionID, next); !reflect.DeepEqual(got, next) {
					t.Fatal("fresh one-shot request inherited another run's instructions")
				}
			})
		}
	}
}

func TestInlineSkillAnchorsToSuccessfulAdmissionTurn(t *testing.T) {
	tool := inlineSkillTool(t)
	attempts := 0
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error {
		attempts++
		if attempts == 1 {
			return errors.New("temporarily unavailable")
		}
		return nil
	})
	const request = "Please use /computer-use."
	history := []core.Message{core.SystemText("system"), core.UserText(request)}
	failed := inlineContext(t, tool, "one", history)
	if !reflect.DeepEqual(failed, history) {
		t.Fatal("failed admission changed request context")
	}
	history = append(history, core.AssistantText("Unavailable."), core.UserText(request))
	first := inlineContext(t, tool, "one", history)
	if !reflect.DeepEqual(first[:len(failed)], failed) || first[len(first)-2].Role != core.RoleDeveloper {
		t.Fatal("retry inserted instructions before an already-delivered turn")
	}
	history = append(history, core.AssistantText("Done."), core.UserText("Continue."))
	next := inlineContext(t, tool, "one", history)
	if !reflect.DeepEqual(next[:len(first)], first) || inlineBodyCount(next) != 1 || attempts != 2 {
		t.Fatal("replayed instructions moved from their successful admission turn")
	}
}

func TestInlineSkillLaterAlphabeticalSkillPreservesDeliveredPrefix(t *testing.T) {
	tool := NewActivateSkillTool(toolTestSkillRegistry(t, map[string]string{
		"computer-use": inlineSkillManifest,
		"aaa-skill":    strings.ReplaceAll(inlineSkillManifest, "computer-use", "aaa-skill"),
	}), nil)
	tool.SetOnCodeModuleActivated(func(*skills.Activation) error { return nil })
	history := []core.Message{core.SystemText("system"), core.UserText("Use /computer-use.")}
	first := inlineContext(t, tool, "one", history)
	history = append(history, core.AssistantText("Done."), core.UserText("Now use /aaa-skill."))
	second := inlineContext(t, tool, "one", history)
	if !reflect.DeepEqual(second[:len(first)], first) || second[len(second)-2].Role != core.RoleDeveloper {
		t.Fatal("later alphabetical skill changed the already-delivered prefix")
	}
	history = append(history, core.AssistantText("Done again."), core.UserText("Continue."))
	third := inlineContext(t, tool, "one", history)
	if !reflect.DeepEqual(third[:len(second)], second) {
		t.Fatal("multiple cached skills moved on the next request")
	}
}

// A compaction must not lose the skill that the user just asked for.
func TestInlineSkillSurvivesCompaction(t *testing.T) {
	for _, soft := range []bool{false, true} {
		t.Run(fmt.Sprintf("soft=%t", soft), func(t *testing.T) {
			tool := inlineSkillTool(t)
			tool.SetOnCodeModuleActivated(func(*skills.Activation) error { return nil })
			c := testutil.NewConversation(t, core.Capabilities{ToolCalls: true, ManagesOwnContext: !soft}, tool)
			c.Request.Messages = append(c.Request.Messages, core.UserText(strings.Repeat("old words ", 6700)), core.AssistantText("noted"))
			if soft {
				config := engine.DefaultCompactionConfig()
				config.SoftThresholdRatio, config.HardThresholdRatio = .7, .95
				c.SetCompaction(20_000, config)
				c.Provider.AddTextResponse("The brief.")
			} else {
				c.Provider.AddError(&core.HistoryTooLargeError{Budget: 6000})
			}
			c.Provider.AddTextResponse("ok").AddTextResponse("ok")
			requests := c.Send(core.UserText("Use /computer-use to take a screenshot."))
			if len(requests) != 2 || requests[0].CacheRoutingID == requests[1].CacheRoutingID {
				t.Fatalf("got %d requests, want a compaction between two", len(requests))
			}
			for i, request := range append(requests, c.Send(core.UserText("Continue."))...) {
				if got := inlineBodyCount(request.Messages); got != 1 {
					t.Errorf("request %d has the instructions %d times: %q", i, got, testutil.MessageTexts(request.Messages))
				}
			}
		})
	}
}

func TestInlineSkillSurvivesRestart(t *testing.T) {
	registry := toolTestSkillRegistry(t, map[string]string{"computer-use": inlineSkillManifest})
	records, admissions := &testutil.SessionRecords{}, 0
	var tool *ActivateSkillTool
	restart := func() {
		tool = NewActivateSkillTool(registry, nil)
		tool.SetSessionRecords(func() core.SessionRecords { return core.SessionRecords{Store: records} })
		tool.SetOnCodeModuleActivated(func(*skills.Activation) error { admissions++; return nil })
	}
	restart()
	history := []core.Message{core.SystemText("system"), core.UserText("Hello."), core.AssistantText("Hi."), core.UserText("Use /computer-use.")}
	sent := inlineContext(t, tool, "one", history)
	next := func(text string, wantAdmissions int) {
		t.Helper()
		history = append(history, core.AssistantText("Done."), core.UserText(text))
		got := inlineContext(t, tool, "one", history)
		if inlineBodyCount(got) != 1 || len(got) != len(sent)+2 || !reflect.DeepEqual(got[:len(sent)], sent) {
			t.Fatalf("%q changed messages already sent:\n before %q\n after  %q", text, testutil.MessageTexts(sent), testutil.MessageTexts(got))
		}
		if admissions != wantAdmissions {
			t.Fatalf("%q: activated %d times, want %d", text, admissions, wantAdmissions)
		}
		sent = got
	}
	next("Continue.", 1)
	restart()
	next("Still there?", 1) // The instructions stay, but only a mention activates what they need.
	next("Use /computer-use again.", 2)
	tool.ResetSessionState("one")
	next("After an undo.", 2)

	restart()
	compacted := []core.Message{core.SystemText("system"), core.UserText("Summary."), core.UserText("Continue.")}
	if got := inlineContext(t, tool, "one", compacted); !reflect.DeepEqual(got, compacted) {
		t.Fatalf("restored instructions the compacted conversation doesn't have: %q", testutil.MessageTexts(got))
	}
	if got := inlineContext(t, tool, "two", history[:4]); inlineBodyCount(got) != 1 || admissions != 3 {
		t.Fatalf("another session used this one's instructions: activated %d times", admissions)
	}
}

// Once another message has taken its place, sending an undone message again must
// not bring back the skill that it had.
func TestUndoneSkillStaysGone(t *testing.T) {
	registry := toolTestSkillRegistry(t, map[string]string{"computer-use": inlineSkillManifest})
	records := &testutil.SessionRecords{}
	start := func() *ActivateSkillTool {
		tool := NewActivateSkillTool(registry, nil)
		tool.SetSessionRecords(func() core.SessionRecords { return core.SessionRecords{Store: records} })
		tool.SetOnCodeModuleActivated(func(*skills.Activation) error { return nil })
		return tool
	}
	bodies := func(tool *ActivateSkillTool, text string) int {
		t.Helper()
		return inlineBodyCount(inlineContext(t, tool, "one", []core.Message{core.SystemText("system"), core.UserText("Hello."), core.AssistantText("Hi."), core.UserText(text)}))
	}
	tool := start()
	if _, err := tool.Execute(core.ContextWithSessionID(context.Background(), "one"), json.RawMessage(`{"name":"computer-use"}`)); err != nil {
		t.Fatal(err)
	}
	if got := bodies(tool, "Continue."); got != 1 {
		t.Fatalf("the instructions were sent %d times", got)
	}
	tool.ResetSessionState("one")
	if got := bodies(tool, "Something else."); got != 0 {
		t.Fatalf("another message got the instructions %d times", got)
	}
	if got := bodies(start(), "Continue."); got != 0 {
		t.Errorf("the undone message brought the instructions back %d times", got)
	}
}

// The transcript has what activate_skill returned, unless that was shortened.
func TestSkillActivationKeepsSentMessages(t *testing.T) {
	for _, tc := range []struct {
		name, first string
		shorten     bool
		want        int
	}{
		{name: "complete result", first: "Hello.", want: 1},
		{name: "complete result after a mention", first: "Use /computer-use.", want: 2},
		{name: "shortened result", first: "Hello.", shorten: true, want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tool := inlineSkillTool(t)
			tool.SetOnCodeModuleActivated(func(*skills.Activation) error { return nil })
			history := []core.Message{core.SystemText("system"), core.UserText(tc.first)}
			sent := inlineContext(t, tool, "one", history)
			out, err := tool.Execute(core.ContextWithSessionID(context.Background(), "one"), json.RawMessage(`{"name":"computer-use"}`))
			if err != nil {
				t.Fatal(err)
			}
			if tc.shorten {
				out.Content = out.Content[:20]
			}
			result := core.ToolResultMessage("activation", ActivateSkillToolName, out.Content, nil)
			sent, history = append(sent, result), append(history, result)
			for _, text := range []string{"Continue.", "And again."} {
				history = append(history, core.UserText(text))
				got := inlineContext(t, tool, "one", history)
				if !reflect.DeepEqual(got[:len(sent)], sent) || inlineBodyCount(got) != tc.want {
					t.Fatalf("%q: want %d copies of the instructions and the messages already sent:\n before %q\n after  %q", text, tc.want, testutil.MessageTexts(sent), testutil.MessageTexts(got))
				}
				sent = got
			}
		})
	}
}
