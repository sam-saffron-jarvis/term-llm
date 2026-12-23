package core

import (
	"reflect"
	"slices"
	"testing"
)

func TestWithTurnContextPolicyPlacement(t *testing.T) {
	policy := DeveloperText("current context")
	for _, test := range []struct {
		name     string
		messages []Message
		want     []Role
	}{
		{"empty", nil, []Role{RoleDeveloper}},
		{"no user", []Message{SystemText("system"), AssistantText("answer")}, []Role{RoleDeveloper, RoleSystem, RoleAssistant}},
		{"latest user", []Message{SystemText("system"), UserText("first"), AssistantText("answer"), UserText("follow-up")}, []Role{RoleSystem, RoleUser, RoleAssistant, RoleDeveloper, RoleUser}},
		{"trailing tool", []Message{UserText("question"), AssistantText("tool call"), {Role: RoleTool}}, []Role{RoleDeveloper, RoleUser, RoleAssistant, RoleTool}},
		{"already there", []Message{RequestOnlyText(RoleDeveloper, "current context"), UserText("question"), AssistantText("answer"), UserText("follow-up")}, []Role{RoleDeveloper, RoleUser, RoleAssistant, RoleUser}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Spare capacity catches accidental append-based mutation of history.
			backing := make([]Message, len(test.messages)+2)
			copy(backing, test.messages)
			backing[len(test.messages)] = UserText("capacity canary")
			before := append([]Message(nil), backing...)
			got := WithTurnContext(backing[:len(test.messages)], []Message{policy})
			roles := make([]Role, len(got))
			for i := range got {
				roles[i] = got[i].Role
				if got[i].Role == RoleDeveloper && !got[i].RequestOnly {
					t.Error("context looks like a saved message")
				}
			}
			if !reflect.DeepEqual(roles, test.want) {
				t.Fatalf("roles = %v, want %v", roles, test.want)
			}
			if !reflect.DeepEqual(backing, before) {
				t.Fatal("insertion mutated the source backing array")
			}
		})
	}
}

func TestWithTurnContextAbsent(t *testing.T) {
	messages := []Message{UserText("unchanged")}
	if got := WithTurnContext(messages, nil); &got[0] != &messages[0] {
		t.Fatal("absent context copied the transcript")
	}
	if got := WithTurnContext(nil, nil); got != nil {
		t.Fatalf("nil conversation became %#v", got)
	}
}

// Native sessions get what follows the last request, whether or not the
// request-only messages in it are still there.
func TestUnsentMessages(t *testing.T) {
	context := func(text string) Message { return RequestOnlyText(RoleDeveloper, text) }
	reply := []Message{UserText("first"), AssistantText("reply"), UserText("second")}
	with := func(messages ...Message) []Message { return append([]Message{SystemText("system")}, messages...) }
	for _, test := range []struct {
		name       string
		sent, next []Message
		want       []string
	}{
		{"new session", nil, with(context("plan"), UserText("first")), []string{"system", "plan", "first"}},
		{"unchanged request", with(context("plan"), UserText("first"), context("hint")), with(context("plan"), UserText("first"), context("hint")), nil},
		{"next message", with(UserText("first")), with(reply...), []string{"reply", "second"}},
		{"context left out", with(context("plan"), UserText("first"), context("hint")), with(reply...), []string{"reply", "second"}},
		{"context added above", with(UserText("first")), with(append([]Message{context("plan")}, reply...)...), []string{"reply", "second"}},
		{"context added", with(UserText("first")), with(UserText("first"), AssistantText("reply"), context("plan"), UserText("second")), []string{"reply", "plan", "second"}},
		{"other context after a failed turn", with(UserText("first"), context("terminal"), context("hint")), with(UserText("first"), context("terminal"), context("plan"), UserText("second")), []string{"plan", "second"}},
		{"during a turn", with(UserText("first"), context("hint")), with(UserText("first"), context("hint"), AssistantText("reply"), context("news")), []string{"reply", "news"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			saved, trailing := SentMessages(test.sent)
			if got := outline(Unsent(test.next, saved, trailing)); !slices.Equal(got, test.want) {
				t.Fatalf("unsent = %q, want %q", got, test.want)
			}
		})
	}
}

func TestSavedMessagesAndLatestPrompt(t *testing.T) {
	messages := []Message{SystemText("system"), RequestOnlyText(RoleDeveloper, "plan"), UserText("first"), AssistantText("reply"), RequestOnlyText(RoleUser, "go on")}
	if got, want := outline(SavedMessages(messages)), []string{"system", "first", "reply"}; !slices.Equal(got, want) {
		t.Fatalf("saved = %q, want %q", got, want)
	}
	if got, want := outline(messages), []string{"system", "plan", "first", "reply", "go on"}; !slices.Equal(got, want) {
		t.Fatalf("SavedMessages changed its input to %q", got)
	}
	if got, want := outline(LatestPrompt(messages)), []string{"first", "reply", "go on"}; !slices.Equal(got, want) {
		t.Fatalf("latest prompt = %q, want %q", got, want)
	}
	if got := LatestPrompt(messages[:2]); len(got) != 2 {
		t.Fatalf("without a prompt = %q, want everything", outline(got))
	}
}
