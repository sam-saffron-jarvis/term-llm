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

func TestClaudeUnacknowledgedFailureDiscardsNativeCursor(t *testing.T) {
	for _, laterTurn := range []bool{false, true} {
		name := "initial turn"
		if laterTurn {
			name = "later turn"
		}
		t.Run(name, func(t *testing.T) {
			h := newClaudeContinuationHarness(t, "native-session")
			messages := []core.Message{core.UserText("original task")}
			if laterTurn {
				h.turn(t, messages...)
				if h.provider.messagesSent == 0 {
					t.Fatal("successful turn did not establish native cursor")
				}
				messages = append(messages, core.AssistantText("earlier reply"), core.UserText("failed turn instruction"))
			}
			crash := errors.New("process exited with status 2 before terminal result")
			h.provider.commandRunner = func(_ context.Context, _ []string, _, _, _ string, _ bool, _ eventSender, _, _ bool) error {
				// A system message can establish a native ID before the process crashes.
				h.provider.sessionID = "native-session"
				return crash
			}
			stream, err := h.provider.Stream(context.Background(), core.Request{Messages: messages})
			must.NoErr(t, err)
			for {
				var event core.Event
				event, err = stream.Recv()
				if event.Err != nil {
					err = event.Err
				}
				if err != nil {
					break
				}
			}
			stream.Close()
			if err == io.EOF || !errors.Is(err, crash) {
				t.Fatalf("stream failure = %v", err)
			}
			if state, ok := h.provider.ExportProviderState(); ok || len(state) != 0 {
				t.Fatalf("untrusted state survived: %s", state)
			}
			if h.provider.messagesSent != 0 || h.provider.transcriptDigest != "" {
				t.Fatal("stale cursor survived native reset")
			}

			h.provider.commandRunner = func(_ context.Context, args []string, _, prompt, _ string, _ bool, send eventSender, _, _ bool) error {
				h.args, h.stdin = args, prompt
				return send.Send(core.Event{Type: core.EventTextDelta, Text: "recovered"})
			}
			messages = append(messages, core.UserText("continue"))
			h.turn(t, messages...)
			if h.resumed() {
				t.Fatalf("unacknowledged failure resumed native session: %v", h.args)
			}
			if laterTurn && !strings.Contains(h.stdin, "failed turn instruction") {
				t.Fatalf("fallback lost failed instruction: %s", h.stdin)
			}
		})
	}
}

func TestClaudeResumeBoundarySurvivesSystemPromptChange(t *testing.T) {
	transcript := []core.Message{core.SystemText("prompt v1"), core.UserText("hi"), core.AssistantText("hello")}
	changedPrompt := append([]core.Message{core.SystemText("prompt v2")}, transcript[1:]...)
	rewritten := []core.Message{core.SystemText("prompt v1"), core.UserText("bye"), core.AssistantText("hello")}

	for name, digest := range map[string]string{
		"current": claudeTranscriptDigest(transcript, 3),
		"legacy":  claudeDigest(transcript, 3, true),
	} {
		p := &ClaudeBinProvider{sessionID: "s", messagesSent: 3, transcriptDigest: digest}
		if !p.resumeBoundaryValid(core.Request{Messages: transcript}) {
			t.Fatalf("%s digest rejected its own transcript", name)
		}
		if name == "current" && !p.resumeBoundaryValid(core.Request{Messages: changedPrompt}) {
			t.Fatal("system prompt change must not invalidate the resume boundary")
		}
		if p.resumeBoundaryValid(core.Request{Messages: rewritten}) {
			t.Fatalf("%s digest accepted a rewritten user turn", name)
		}
	}
}

// A resumed native session that the API rejects as too long can never be
// resumed successfully: Claude Code re-sends its whole context with every later
// turn, however short. Keeping its cursor wedged a web session permanently
// ("hi" -> "Prompt is too long"), and Claude Code cannot natively compact a
// single oversized exchange. The cursor must be discarded instead.
func TestClaudePromptTooLongDiscardsNativeSession(t *testing.T) {
	h := newClaudeContinuationHarness(t, "native-session")
	messages := []core.Message{core.UserText("original task")}
	h.turn(t, messages...)
	if _, ok := h.provider.ExportProviderState(); !ok {
		t.Fatal("successful turn did not establish native state")
	}

	tooLong := errors.New("claude API error: Prompt is too long · the request is ~1129868 tokens (limit 1000000)")
	attempts := 0
	h.provider.commandRunner = func(_ context.Context, _ []string, _, _, _ string, _ bool, _ eventSender, _, _ bool) error {
		attempts++
		h.provider.sessionID = "native-session"
		return tooLong
	}
	messages = append(messages, core.AssistantText("earlier reply"), core.UserText("hi"))
	stream, err := h.provider.Stream(context.Background(), core.Request{Messages: messages})
	must.NoErr(t, err)
	for {
		var event core.Event
		event, err = stream.Recv()
		if event.Err != nil {
			err = event.Err
		}
		if err != nil {
			break
		}
	}
	stream.Close()
	if !errors.Is(err, tooLong) {
		t.Fatalf("stream failure = %v", err)
	}
	if attempts == 0 {
		t.Fatal("command never ran")
	}
	if state, ok := h.provider.ExportProviderState(); ok || len(state) != 0 {
		t.Fatalf("oversized native session would be resumed: %s", state)
	}

	h.provider.commandRunner = func(_ context.Context, args []string, _, prompt, _ string, _ bool, send eventSender, _, _ bool) error {
		h.args, h.stdin = args, prompt
		h.provider.sessionID = "fresh-session"
		return send.Send(core.Event{Type: core.EventTextDelta, Text: "recovered"})
	}
	messages = append(messages, core.UserText("oh hello"))
	h.turn(t, messages...)
	if h.resumed() {
		t.Fatalf("next turn resumed the oversized session: %v", h.args)
	}
	if text := h.inputText(t); !strings.Contains(text, "original task") || !strings.Contains(text, "oh hello") {
		t.Fatalf("fresh turn did not replay the durable transcript: %s", text)
	}
}

// Sessions saved by older versions counted request-only context too. They
// resume, and count only saved messages from then on.
func TestClaudeResumesSessionThatCountedContext(t *testing.T) {
	history := []core.Message{core.SystemText("be helpful"), core.UserText("turn one"), core.AssistantText("answer one"), core.UserText("turn two")}
	counted := []core.Message{history[0], core.RequestOnlyText(core.RoleDeveloper, "guidance"), history[1]}
	req := core.Request{Messages: history, ProviderConversation: &core.ProviderConversation{
		Messages: history,
		Earlier:  func(int) [][]core.Message { return [][]core.Message{counted[:1], counted} },
	}}
	for digest, resumes := range map[string]bool{claudeTranscriptDigest(counted, 3): true, "of another conversation": false} {
		h := newClaudeContinuationHarness(t, "session-1")
		h.provider.sessionID, h.provider.messagesSent, h.provider.transcriptDigest = "session-1", len(counted), digest
		h.request(t, req)
		if got := h.inputText(t); h.resumed() != resumes || (got == "turn two") != resumes {
			t.Fatalf("resumed = %v with %q, want %v", h.resumed(), got, resumes)
		}
		if h.provider.messagesSent != len(history) || h.provider.transcriptDigest != claudeTranscriptDigest(history, len(history)) {
			t.Fatalf("counted %d messages, want the %d saved ones", h.provider.messagesSent, len(history))
		}
	}
}

// An API error means that Claude Code has the message. Trying again must not
// send it the whole conversation on top of its own copy.
func TestClaudeRetryAfterAPIErrorRepeatsOnlyThePrompt(t *testing.T) {
	h := newClaudeContinuationHarness(t, "session-1")
	history := []core.Message{core.SystemText("be helpful"), core.UserText("turn one")}
	h.turn(t, history...)
	history = append(history, core.AssistantText("answer one"), core.UserText("turn two"))
	succeed := h.provider.commandRunner
	h.provider.commandRunner = func(context.Context, []string, string, string, string, bool, eventSender, bool, bool) error {
		return errors.New("claude API error: overloaded")
	}
	stream, err := h.provider.Stream(t.Context(), core.Request{Messages: history})
	must.NoErr(t, err)
	if event, err := stream.Recv(); err != nil || event.Err == nil {
		t.Fatalf("event = %+v, %v, want the API error", event, err)
	}
	stream.Close()

	h.provider.commandRunner = succeed
	h.turn(t, history...)
	if got := h.inputText(t); !h.resumed() || got != "turn two" {
		t.Fatalf("resumed = %v with %q, want only the failed message", h.resumed(), got)
	}
}
