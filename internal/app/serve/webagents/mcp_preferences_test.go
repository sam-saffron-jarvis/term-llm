package webagents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDraftApprovalActionsIgnoreMCPPreferences(t *testing.T) {
	cfg := testConfig(t)
	writeTestAgent(t, cfg, "enabled", "")
	writeTestAgent(t, cfg, "disabled", "mcp: [{name: github}]\n")
	mcpPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "mcp.json")
	must.NoErr(t, os.WriteFile(mcpPath, []byte(`{"servers":{"github":{"command":"must-not-start"}}}`), 0600))
	names, empty := []string{"github"}, []string{}
	cfg.Agents.Preferences = map[string]config.AgentPreference{
		"enabled":  {MCP: &names},
		"disabled": {MCP: &empty},
	}
	actions := DraftApprovalActions(cfg, "", false)
	if governed, known := actions["enabled"]; !known || governed {
		t.Fatalf("preference-selected MCP capability = %v (known %v); want known no local approvals", governed, known)
	}
	if governed, known := actions["disabled"]; !known || governed {
		t.Fatalf("disabled default capability = %v (known %v); want known no approval actions", governed, known)
	}
	if governed, known := actions[""]; !known || governed {
		t.Fatalf("Chat inherited agent defaults: %v (known %v)", governed, known)
	}
}
