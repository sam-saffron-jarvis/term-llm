package export

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestExportsKeepAgentMentionContextHidden(t *testing.T) {
	stored := session.NewMessage("session", core.Message{Role: core.RoleUser, Parts: []core.Part{
		{Type: core.PartText, Text: "ask @agent:codebase to inspect this"},
		{Type: core.PartAgentMention, Text: "<term_llm_agent_mentions>hidden-delegation-sentinel</term_llm_agent_mentions>"},
	}}, 0)
	sess := &session.Session{ID: session.NewID(), Name: "agent mentions", Provider: "mock", Model: "mock", Mode: session.ModeChat}
	messages := []session.Message{*stored}

	markdown := ToMarkdown(sess, messages, Options{})
	html, err := ToHTML(sess, messages, Options{})
	must.NoErr(t, err)
	for name, output := range map[string]string{"markdown": markdown, "html": html} {
		if strings.Contains(output, "hidden-delegation-sentinel") || !strings.Contains(output, "@agent:codebase") {
			t.Fatalf("%s export leaked hidden context or lost visible text: %q", name, output)
		}
	}
}
