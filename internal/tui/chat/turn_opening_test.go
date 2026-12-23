package chat

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/ui"
)

// A system prompt comes before the conversation, so a second copy of it would
// lose the cache of everything that was said.
func TestResumedChatSendsOneSystemPrompt(t *testing.T) {
	prompt := []core.Message{core.SystemText("Be brief.")}
	turn := []core.Message{core.UserText("Question?"), core.AssistantText("Answer.")}
	summary := []core.Message{core.UserText("[Context Compaction]\nWhat happened so far."), core.AssistantText(engine.CompactionAckText)}
	for _, test := range []struct {
		name                    string
		saved, compacted, later []core.Message
		conversation            []core.Message // sent after the prompt
		prompts                 int            // saved in the end
	}{
		{name: "prompt saved", saved: slices.Concat(prompt, turn), conversation: turn, prompts: 1},
		{name: "prompt not saved", saved: turn, conversation: turn, prompts: 1},
		{name: "compacted", saved: slices.Concat(prompt, turn), compacted: slices.Concat(prompt, summary), conversation: summary, prompts: 1},
		{
			name:  "compacted with a copy saved since",
			saved: slices.Concat(prompt, turn), compacted: slices.Concat(prompt, summary), later: slices.Concat(prompt, turn),
			conversation: slices.Concat(summary, turn), prompts: 2,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = store.Close() })
			sess := &session.Session{ID: session.NewID(), Provider: "mock", ProviderKey: "mock", Model: "mock-model", Mode: session.ModeChat, Origin: session.OriginTUI}
			if err := store.Create(t.Context(), sess); err != nil {
				t.Fatal(err)
			}
			save := func(messages []core.Message) {
				for _, message := range messages {
					if err := store.AddMessage(t.Context(), sess.ID, session.NewMessage(sess.ID, message, -1)); err != nil {
						t.Fatal(err)
					}
				}
			}
			save(test.saved)
			if test.compacted != nil {
				if _, _, _, err := session.ApplyCompaction(t.Context(), store, sess, nil, &engine.CompactionResult{NewMessages: test.compacted}); err != nil {
					t.Fatal(err)
				}
			}
			save(test.later)

			want := slices.Concat([]string{"system: Be brief."}, chatTexts(test.conversation))
			for _, process := range [][]string{{"One.", "Two."}, {"Three."}, {"Four."}} {
				for i, sent := range resumedChatRequests(t, store, sess.ID, "Be brief.", process) {
					want = append(want, "user: "+process[i])
					if got := chatTexts(sent); !slices.Equal(got, want) {
						t.Fatalf("%s\n sent %q\n want %q", process[i], got, want)
					}
					want = append(want, "assistant: Done.")
				}
			}
			prompts := 0
			for _, role := range storedRoles(t, store, sess.ID) {
				if role == core.RoleSystem {
					prompts++
				}
			}
			if prompts != test.prompts {
				t.Fatalf("saved %d system prompts, want %d", prompts, test.prompts)
			}
		})
	}
}

// resumedChatRequests loads a chat as a new process would, and returns what it
// sent for each message.
func resumedChatRequests(t *testing.T, store *session.SQLiteStore, id, instructions string, messages []string) [][]core.Message {
	t.Helper()
	sess, err := store.Get(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	provider := mockprovider.NewMockProvider("mock")
	for range messages {
		provider.AddTextResponse("Done.")
	}
	cfg := &config.Config{DefaultProvider: "mock", Chat: config.ChatConfig{Instructions: instructions, TerminalTitle: string(TerminalTitleOff)}}
	m := New(cfg, provider, engine.NewEngine(provider, nil), "mock", "mock-model", nil, 20, false, false, false, nil, "", "", false, "", store, sess, false, nil, false, false, "", "", false)
	manager := NewMainRunManager(context.Background())
	defer manager.Close(time.Second)
	m.SetMainRunManager(manager)
	for _, message := range messages {
		_, _ = m.sendMessage(message)
		if got := m.currentSystemPromptText(); got != instructions { // A handover during the turn needs it.
			t.Fatalf("%s: prompt in memory = %q, want %q", message, got, instructions)
		}
		if msg := m.startStream(message)(); msg == nil {
			t.Fatalf("%s: the turn did not start", message)
		}
		waitBarrierRun(t, manager, id)
		_, _ = m.Update(streamEventMsg{event: ui.DoneEvent(0), generation: m.streamGeneration})
	}
	var sent [][]core.Message
	for _, request := range provider.RecordedRequests() {
		sent = append(sent, request.Messages)
	}
	if len(sent) != len(messages) {
		t.Fatalf("%d requests for %d messages", len(sent), len(messages))
	}
	return sent
}

func chatTexts(messages []core.Message) []string {
	out := make([]string, len(messages))
	for i, message := range messages {
		out[i] = string(message.Role) + ": " + core.MessageText(message)
	}
	return out
}
