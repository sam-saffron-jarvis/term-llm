package swarm

import (
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
)

type fakeSteerer struct {
	pending  map[string]engine.QueuedSteering
	finished bool
}

func (f *fakeSteerer) QueueSteeringWithStatus(e engine.QueuedSteering) (string, engine.SteeringQueueStatus) {
	if f.finished {
		return e.ID, engine.SteeringQueueRunFinished
	}
	f.pending[e.ID] = e
	return e.ID, engine.SteeringQueueQueued
}

func (f *fakeSteerer) CancelSteering(id string) bool {
	_, ok := f.pending[id]
	delete(f.pending, id)
	return ok
}

func (f *fakeSteerer) UpdateSteering(id string, message core.Message, displayText string) bool {
	entry, ok := f.pending[id]
	if ok {
		entry.Message, entry.DisplayText = message, displayText
		f.pending[id] = entry
	}
	return ok
}

// commit empties the queue as the engine does at a safe boundary.
func (f *fakeSteerer) commit(t *testing.T) string {
	t.Helper()
	if len(f.pending) > 1 {
		t.Fatalf("got %d separate interjections, want one batch", len(f.pending))
	}
	var text string
	for id, entry := range f.pending {
		text = entry.Message.Parts[1].Text
		delete(f.pending, id)
	}
	return text
}

func inboxBoard(names ...string) (*Board, *fakeSteerer) {
	b := NewBoard()
	members := make([]Member, len(names))
	for i, name := range names {
		members[i].ID = name
	}
	b.openInboxes(members)
	f := &fakeSteerer{pending: map[string]engine.QueuedSteering{}}
	b.inboxes[names[0]].attach(f)
	return b, f
}

func TestInboxBatchesUntilCommittedWithoutRepeats(t *testing.T) {
	b, f := inboxBoard("b01", "b02", "b03")
	for _, m := range []string{"b01: first", "nothing for anyone", "b03 -> B01 second"} {
		if _, err := b.Post("b02", m); err != nil {
			t.Fatal(err)
		}
	}
	got := f.commit(t)
	if !strings.Contains(got, "first") || !strings.Contains(got, "second") || strings.Contains(got, "nothing") {
		t.Fatalf("batch = %q", got)
	}
	_, _ = b.Post("b02", "b01: third")
	if got := f.commit(t); strings.Contains(got, "first") || !strings.Contains(got, "third") {
		t.Fatalf("second batch = %q", got)
	}
}

func TestInboxSkipsPostsAlreadyRead(t *testing.T) {
	b, f := inboxBoard("b01", "b02")
	_, _ = b.Post("b02", "b01: seen")
	if _, err := b.Read(t.Context(), "b01", nil, 0); err != nil {
		t.Fatal(err)
	}
	if len(f.pending) != 0 {
		t.Fatal("a post already read was still queued")
	}
	_, _ = b.Post("b02", "b01: unseen")
	if got := f.commit(t); strings.Contains(got, ": seen") || !strings.Contains(got, "unseen") {
		t.Fatalf("batch = %q", got)
	}
}

func TestInboxWaitsForStartAndReportsFinished(t *testing.T) {
	b, _ := inboxBoard("b01", "b02")
	_, state, _ := b.post("b01", "b02: before you start")
	if state["b02"] != deliveryQueued {
		t.Fatalf("queued member state = %v", state)
	}
	late := &fakeSteerer{pending: map[string]engine.QueuedSteering{}}
	b.inboxes["b02"].attach(late)
	if got := late.commit(t); !strings.Contains(got, "before you start") {
		t.Fatalf("late member got %q", got)
	}
	late.finished = true
	if _, state, _ = b.post("b01", "b02: too late"); state["b02"] != deliveryFinished {
		t.Fatalf("finished member state = %v", state)
	}
}

func TestInboxStopsEndlessReplies(t *testing.T) {
	b, f := inboxBoard("b01", "b02")
	for range inboxDeliveryLimit {
		_, _ = b.Post("b02", "b01: ping")
		f.commit(t)
	}
	if _, state, _ := b.post("b02", "b01: ping"); state["b01"] != deliveryLimited || len(f.pending) != 0 {
		t.Fatalf("state = %v with %d pending", state, len(f.pending))
	}
}

func TestInboxIgnoresOwnAndSystemPosts(t *testing.T) {
	b, f := inboxBoard("b01", "b02")
	_, _ = b.Post("b01", "b01 here")
	_, _ = b.Post("system", "Swarm member b01 exited")
	if len(f.pending) != 0 {
		t.Fatal("own or system post was delivered")
	}
}

func TestMentions(t *testing.T) {
	members := []string{"b01", "b02", "b03", "parser-lead"}
	for message, want := range map[string]string{
		"BLOCKED b03 -> b01 | need a format": "b01 b03",
		"b47 -> b01/b02/b03 source finding":  "b01 b02 b03",
		"b01/integrator please":              "b01",
		"b01-b03 are done, thanks b02.":      "b01 b02 b03",
		"b01's parser":                       "b01",
		"ask @Parser-Lead (or b02)":          "b02 parser-lead",
		"see parts/b01/main.go and b02.go":   "",
		"b01-notes, xb01, b011, b01_x":       "",
		"READY b01->b02":                     "b01 b02",
	} {
		if got := strings.Join(mentions(message, members), " "); got != want {
			t.Errorf("mentions(%q) = %q, want %q", message, got, want)
		}
	}
}

func TestNamedMembers(t *testing.T) {
	got, err := expandSwarmMembers([]Assignment{{Agent: "a", Prompt: "p", Name: "b01"}, {Agent: "a", Prompt: "p"}}, "")
	if err != nil || !slices.Equal([]string{got[0].ID, got[1].ID}, []string{"b01", "w02"}) {
		t.Fatalf("members = %+v, %v", got, err)
	}
	for _, bad := range [][]Assignment{
		{{Agent: "a", Prompt: "p", Name: "b01"}, {Agent: "a", Prompt: "p", Name: "B01"}},
		{{Agent: "a", Prompt: "p", Name: "w02"}, {Agent: "a", Prompt: "p"}},
		{{Agent: "a", Prompt: "p", Name: "b01", Count: 2}},
		{{Agent: "a", Prompt: "p", Name: "System"}},
		{{Agent: "a", Prompt: "p", Name: "two words"}},
	} {
		if _, err := expandSwarmMembers(bad, ""); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
