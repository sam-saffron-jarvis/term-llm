package clibin

import (
	"reflect"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// These CLIs keep the conversation and only get what is new. Finding that must
// work whether or not request-only context comes and goes.
func TestCountedSessionsGetOnlyNewMessages(t *testing.T) {
	context := func(text string) core.Message { return core.RequestOnlyText(core.RoleDeveloper, text) }
	system, one, reply, two := core.SystemText("system"), core.UserText("one"), core.AssistantText("reply"), core.UserText("two")
	providers := map[string]func(sent int, context []string) func(core.Request) ([]core.Message, error){
		"grok": func(sent int, context []string) func(core.Request) ([]core.Message, error) {
			p := NewGrokBinProvider("", nil)
			p.sessionID, p.messagesSent, p.contextSent = "session", sent, context
			return p.messagesForRequest
		},
		"cursor": func(sent int, context []string) func(core.Request) ([]core.Message, error) {
			p := NewCursorBinProvider("", nil)
			p.sessionID, p.messagesSent, p.contextSent = "session", sent, context
			return p.messagesForRequest
		},
		"vibe": func(sent int, context []string) func(core.Request) ([]core.Message, error) {
			p := NewVibeBinProvider("", nil)
			p.sessionID, p.messagesSent, p.contextSent = "session", sent, context
			return p.messagesForRequest
		},
	}
	for _, tc := range []struct {
		name       string
		sent, next []core.Message
		old        bool // saved when the count included context
		want       []string
	}{
		{name: "no context", sent: []core.Message{system, one}, next: []core.Message{system, one, reply, two}, want: []string{"two"}},
		{name: "context left out", sent: []core.Message{system, context("terminal"), context("plan"), one}, next: []core.Message{system, one, reply, two}, want: []string{"two"}},
		{name: "context added above", sent: []core.Message{system, one}, next: []core.Message{system, context("images"), one, reply, two}, want: []string{"two"}},
		{name: "new context", sent: []core.Message{system, one}, next: []core.Message{system, one, reply, context("plan"), two}, want: []string{"plan", "two"}},
		{name: "during a turn", sent: []core.Message{system, one}, next: []core.Message{system, one, reply, context("go on")}, want: []string{"go on"}},
		{name: "other context after a failed turn", sent: []core.Message{system, one, context("hint")}, next: []core.Message{system, one, context("plan"), two}, want: []string{"plan", "two"}},
		{name: "old state", sent: []core.Message{system, one}, old: true, next: []core.Message{system, one, reply, two}, want: []string{"two"}},
		{name: "old state, context left out", sent: []core.Message{system, context("terminal"), context("plan"), one}, old: true, next: []core.Message{system, one, reply, two}, want: []string{"two"}},
		{name: "old state, context kept", sent: []core.Message{system, context("terminal"), one}, old: true, next: []core.Message{system, context("terminal"), one, reply, two}, want: []string{"two"}},
	} {
		for name, resume := range providers {
			t.Run(tc.name+"/"+name, func(t *testing.T) {
				saved, trailing := core.SentMessages(tc.sent)
				if tc.old {
					saved, trailing = len(tc.sent), nil
				}
				messages, err := resume(saved, trailing)(core.Request{Messages: tc.next})
				must.NoErr(t, err)
				var got []string
				for _, message := range messages {
					got = append(got, core.MessageText(message))
				}
				if !slices.Equal(got, tc.want) {
					t.Fatalf("sent %q, want %q", got, tc.want)
				}
			})
		}
	}
}

// The count alone can't tell what a session from before 2026-12-23 has had.
func TestOldSessionStartsOverWhenInDoubt(t *testing.T) {
	system, one, reply, two := core.SystemText("system"), core.UserText("one"), core.AssistantText("reply"), core.UserText("two")
	for name, tc := range map[string]struct {
		sent     int
		messages []core.Message
	}{
		"no reply":          {2, []core.Message{system, one, two}},
		"shorter than sent": {20, []core.Message{system, one, reply, two}},
	} {
		if unsent, ok := unsentMessages(tc.messages, tc.sent, nil); ok {
			t.Errorf("%s: the session would continue with %d messages", name, len(unsent))
		}
	}
}

func TestSentContextSurvivesRestart(t *testing.T) {
	for _, context := range [][]string{{}, {"a", "b"}, nil} {
		p := NewVibeBinProvider("", nil)
		p.sessionID, p.messagesSent, p.contextSent = "session", 4, context
		state, ok := p.ExportProviderState()
		if !ok {
			t.Fatal("no state to resume")
		}
		restored := NewVibeBinProvider("", nil)
		if err := restored.ImportProviderState(state); err != nil || !reflect.DeepEqual(restored.contextSent, context) {
			t.Fatalf("restored %#v from %s, want %#v (%v)", restored.contextSent, state, context, err)
		}
	}
}
