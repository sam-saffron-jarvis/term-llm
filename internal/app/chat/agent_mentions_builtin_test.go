package chat

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestRuntimeAgentMentionCapabilityUsesBuiltinAgentSpawnPolicy(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := &config.Config{}
	cfg.Agents.UseBuiltin = true
	runner, err := appserve.NewSpawnAgentRunnerWithStore(cfg, false, nil, nil, "")
	must.NoErr(t, err)

	registry, err := agents.NewRegistry(agents.RegistryConfig{UseBuiltin: cfg.Agents.UseBuiltin, SearchPaths: cfg.Agents.SearchPaths})
	must.NoErr(t, err)
	registry.SetPreferences(cfg.Agents.Preferences)

	tests := []struct {
		active string
		want   []string
	}{
		{active: "developer", want: []string{"codebase", "developer", "reviewer", "web-researcher"}},
		{active: "active-review", want: []string{"developer", "reviewer"}},
	}
	for _, tt := range tests {
		t.Run(tt.active, func(t *testing.T) {
			active, err := registry.Get(tt.active)
			must.NoErr(t, err)
			manager, err := tools.NewToolManager(&tools.ToolConfig{
				Enabled: []string{tools.SpawnAgentToolName},
				Spawn: tools.SpawnConfig{
					MaxParallel:    active.Spawn.MaxParallel,
					MaxDepth:       active.Spawn.MaxDepth,
					DefaultTimeout: active.Spawn.DefaultTimeout,
					AllowedAgents:  active.Spawn.AllowedAgents,
					AgentModels:    active.Spawn.AgentModels,
				},
			}, cfg)
			must.NoErr(t, err)
			manager.GetSpawnAgentTool().SetRunner(runner)
			eng := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
			manager.SetupEngine(eng)
			capability := RuntimeAgentMentionCapability{Engine: func() *engine.Engine { return eng }, Manager: manager}

			got, err := capability.PermittedAgentNames()
			must.NoErr(t, err)
			if strings.Join(got, ",") != strings.Join(tt.want, ",") {
				t.Fatalf("permitted agents = %#v, want %#v", got, tt.want)
			}
		})
	}
}
