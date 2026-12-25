package serve

import (
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestAgentLegacyToolDisableUsesDescriptor(t *testing.T) {
	agent := &agents.Agent{Tools: agents.ToolsConfig{Disabled: []string{tools.ShowImageToolName}}}
	must.NoErr(t, must.ErrOf(ResolveSessionPrompt(nil, agent, CLIFlags{}, "", t.TempDir(), "", "")))
	enabled := ResolveSessionTools(agent, CLIFlags{})
	names := strings.Split(enabled, ",")
	if slices.Contains(names, tools.ShowMediaToolName) {
		t.Fatalf("legacy disable left show_media enabled: %v", names)
	}
	if !slices.Contains(names, tools.ReadFileToolName) {
		t.Fatalf("legacy disable removed unrelated tools: %v", names)
	}
}
