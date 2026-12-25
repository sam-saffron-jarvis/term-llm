package chat

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
	"gopkg.in/yaml.v3"
)

func TestMCPPolicyScriptHandoverPersistsSearchPathReference(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	dir := filepath.Join(root, "foo")
	must.NoErr(t, os.MkdirAll(dir, 0700))
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: migration-data\nhandover_script: ./handover.sh\nmcp: [{name: restricted}]\n"), 0600))
	cfg := &config.Config{Agents: config.AgentsConfig{SearchPaths: []string{root}}}
	registry, err := agents.NewRegistry(agents.RegistryConfig{SearchPaths: []string{root}})
	must.NoErr(t, err)
	target, err := registry.Get("foo")
	must.NoErr(t, err)
	previous := runHandoverScriptForCmd
	runHandoverScriptForCmd = func(context.Context, *tools.ApprovalManager, *agents.Agent, string, []tools.TranscriptEntry) (string, error) {
		return "handover document", nil
	}
	t.Cleanup(func() { runHandoverScriptForCmd = previous })
	msg := handoverScriptCmd(context.Background(), nil, target, "source", target, "", true, "")().(handoverDoneMsg)
	must.NoErr(t, msg.err)
	if msg.agentName != dir {
		t.Fatalf("script persisted YAML name instead of source reference: %q", msg.agentName)
	}
	model := newCmdTestModel(&mockStore{})
	model.config = cfg
	sess := model.buildHandoverSession(&msg, target)
	if sess.Agent != dir {
		t.Fatalf("session agent=%q want %q", sess.Agent, dir)
	}
	resumed, err := agents.LoadFromPath(sess.Agent)
	must.NoErr(t, err)
	if agents.PolicyIdentity(resumed) != "" {
		t.Fatal("script handover acquired trusted identity")
	}
	policyRoot := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	must.NoErr(t, os.MkdirAll(policyRoot, 0700))
	must.NoErr(t, os.WriteFile(filepath.Join(policyRoot, "config.yaml"), []byte("mcp: {servers: {restricted: {agents: [migration-data]}}}"), 0600))
	manager := mcp.NewManagerWithConfig(&mcp.Config{Servers: map[string]mcp.ServerConfig{"restricted": {}}}, mcp.WithPolicyIdentity(agents.PolicyIdentity(resumed)))
	if manager.CheckAccess("restricted") == nil {
		t.Fatal("search-path YAML name granted access after handover")
	}
	// Even a stale pending display name cannot override resolved provenance.
	msg.agentName = "migration-data"
	if got := model.buildHandoverSession(&msg, target).Agent; got != dir {
		t.Fatalf("stale pending name overrode reference: %q", got)
	}
}

// registeredHandoverTestAgent gives handover fixtures the same registry-owned
// reference as production. A synthetic SourceBuiltin label is not provenance.
func registeredHandoverTestAgent(t *testing.T, fixture *agents.Agent) *agents.Agent {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root, err := agents.GetUserAgentsDir()
	must.NoErr(t, err)
	dir := filepath.Join(root, fixture.Name)
	must.NoErr(t, os.MkdirAll(dir, 0700))
	data, err := yaml.Marshal(fixture)
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "agent.yaml"), data, 0600))
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "system.md"), []byte(fixture.SystemPrompt), 0600))
	registry, err := agents.NewRegistry(agents.RegistryConfig{})
	must.NoErr(t, err)
	agent, err := registry.Get(fixture.Name)
	must.NoErr(t, err)
	return agent
}
