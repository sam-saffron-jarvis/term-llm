package contain_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/contain"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestRenderedAgentBootstrapEnablesScriptBundleAndDirectTools(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	image, err := contain.SyncImage("agent", false)
	must.NoErr(t, err)
	dir := t.TempDir()
	for source, target := range map[string]string{"bootstrap.yaml": "agent.yaml", "system.md": "system.md", "soul.md": "soul.md", "memory/palace.md": "memory/palace.md", "memory/recent.md": "memory/recent.md"} {
		data, err := os.ReadFile(filepath.Join(image.Dir, "bootstrap", source))
		must.NoErr(t, err)
		rendered, err := contain.RenderTemplateContent(data, contain.PlaceholderValues{"AGENT_NAME": "scaffold"})
		must.NoErr(t, err)
		path := filepath.Join(dir, target)
		must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
		must.NoErr(t, os.WriteFile(path, rendered, 0600))
	}
	agent, err := agents.LoadFromDir(dir, agents.SourceUser)
	must.NoErr(t, err)
	cfg := tools.DefaultToolConfig()
	cfg.Enabled = agent.Tools.Enabled
	cfg.Workspace = "none"
	manager, err := tools.NewToolManager(&cfg, &config.Config{})
	must.NoErr(t, err)
	defer manager.ApprovalMgr.Close()
	advertised := map[string]bool{}
	for _, spec := range manager.Registry.GetSpecs() {
		advertised[spec.Name] = true
	}
	for _, name := range []string{"spawn_script", "wait_script", "cancel_script", "read_file", "write_file", "edit_file", "glob", "grep", "shell", "ask_user", "spawn_agent", "view_image", "show_media", "image_generate"} {
		if !advertised[name] || !manager.Registry.IsEnabled(name) {
			t.Errorf("rendered scaffold did not advertise and enable %s through manager", name)
		}
	}
	if advertised["code_mode"] {
		t.Fatal("legacy compatibility tool unexpectedly enabled")
	}
}
