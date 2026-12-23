package ask

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil"
)

// Every `ask --resume` is a new process. It must repeat what the last one sent,
// including what the transcript doesn't store, or the provider's cache is lost.
func TestAskResumeRepeatsSentMessages(t *testing.T) {
	path, _, sess := resumableSession(t, "")
	skill := filepath.Join(os.Getenv("HOME"), "term-llm", "skills", "house-style")
	if err := os.MkdirAll(skill, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skill, "SKILL.md"), []byte("---\nname: house-style\ndescription: How we write.\n---\nSign every message.\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var sent []core.Message
	for _, prompt := range []string{"Write a note as /house-style asks.", "And another.", "One more."} {
		got := resumeAsk(t, path, sess.ID, prompt)
		if n := len(sent); n > len(got) || !reflect.DeepEqual(texts(got[:n]), texts(sent)) {
			t.Fatalf("%s: changed messages already sent:\n before %q\n after  %q", prompt, texts(sent), texts(got))
		}
		if all := strings.Join(texts(got), "\n"); strings.Count(all, "Sign every message.") != 1 {
			t.Fatalf("%s: want the skill's instructions once: %q", prompt, all)
		}
		sent = got
	}
}

// A system prompt comes before the conversation, so a second copy of it would
// lose the cache of everything that was said.
func TestAskResumeSendsOneSystemPrompt(t *testing.T) {
	prompt := []core.Message{core.SystemText("Be brief.")}
	turn := []core.Message{core.UserText("Question?"), core.AssistantText("Answer.")}
	summary := []core.Message{core.UserText("[Context Compaction]\nWhat happened so far."), core.AssistantText(engine.CompactionAckText)}
	for _, test := range []struct {
		name                    string
		saved, compacted, later []core.Message
		conversation            []core.Message // sent after the prompt
		prompts                 int            // saved in the end
	}{
		{name: "empty", prompts: 1},
		{name: "prompt saved", saved: slices.Concat(prompt, turn), conversation: turn, prompts: 1},
		{name: "prompt not saved", saved: turn, conversation: turn},
		{name: "compacted", saved: slices.Concat(prompt, turn), compacted: slices.Concat(prompt, summary), conversation: summary, prompts: 1},
		{
			name:  "compacted with a copy saved for each later message",
			saved: slices.Concat(prompt, turn), compacted: slices.Concat(prompt, summary), later: slices.Concat(prompt, turn, prompt, turn),
			conversation: slices.Concat(summary, turn, turn), prompts: 3,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, store, sess := resumableSession(t, "ask: {instructions: Be brief.}\n")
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

			want := texts(slices.Concat(prompt, test.conversation))
			for _, message := range []string{"One.", "Two.", "Three."} {
				want = append(want, "user: "+message)
				if got := texts(resumeAsk(t, path, sess.ID, message)); !slices.Equal(got, want) {
					t.Fatalf("%s\n sent %q\n want %q", message, got, want)
				}
				want = append(want, "assistant: Done.")
			}
			rows, err := store.GetMessages(t.Context(), sess.ID, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			prompts := 0
			for _, row := range rows {
				if row.Role == core.RoleSystem {
					prompts++
				}
			}
			if prompts != test.prompts {
				t.Fatalf("saved %d system prompts, want %d", prompts, test.prompts)
			}
		})
	}
}

// resumableSession creates an empty session, and isolates the config and
// database that every `ask` process reads.
func resumableSession(t *testing.T, extraConfig string) (string, session.Store, *session.Session) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("CODEX_HOME", filepath.Join(home, "codex"))
	t.Chdir(t.TempDir())
	path := seedAskSessionDB(t, filepath.Join(home, "sessions.db"))
	if err := os.MkdirAll(filepath.Join(home, "term-llm"), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf("default_provider: mock\nproviders: {mock: {model: mock-model}}\nsessions: {enabled: true, path: %q}\n", path) + extraConfig
	if err := os.WriteFile(filepath.Join(home, "term-llm", "config.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	store := testutil.NewSessionInputStore(t, path)
	sess := &session.Session{ID: session.NewID(), CWD: t.TempDir(), Provider: "mock", ProviderKey: "mock", Model: "mock-model", Mode: session.ModeAsk}
	if err := store.Create(t.Context(), sess); err != nil {
		t.Fatal(err)
	}
	return path, store, sess
}

// resumeAsk runs `ask --resume` as a new process would, and returns what it sent.
func resumeAsk(t *testing.T, path, id, prompt string) []core.Message {
	t.Helper()
	defer appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator())()
	provider := mockprovider.NewMockProvider("mock").WithCapabilities(core.Capabilities{ToolCalls: true}).AddTextResponse("Done.")
	var output bytes.Buffer
	deps := testDependencies(&output, &output)
	deps.SessionStore.DBPath = path
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
	opts := Options{Resume: id, Skills: "all", Text: true, Porcelain: true, MaxTurns: 5, Changed: FlagState{Resume: true}}
	if err := Run(t.Context(), []string{prompt}, opts, deps); err != nil {
		t.Fatalf("%s: %v\n%s", prompt, err, output.String())
	}
	requests := provider.RecordedRequests()
	if len(requests) != 1 {
		t.Fatalf("%s: %d requests, want 1", prompt, len(requests))
	}
	return requests[0].Messages
}

func texts(messages []core.Message) []string {
	out := make([]string, len(messages))
	for i, message := range messages {
		out[i] = string(message.Role) + ": " + core.MessageText(message)
	}
	return out
}
