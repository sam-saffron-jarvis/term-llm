package serve

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunnerSkillMCP(t *testing.T) {
	for _, mode := range []string{"preload", "model", "isolated", "linked-direct"} {
		t.Run(mode, func(t *testing.T) {
			cfg, dir, _ := servePreloadDirectories(t)
			shared := newServeMCPHTTPTestServer(t)
			shared.LinkedDevices = true
			writeServeMCPConfig(t, map[string]mcp.ServerConfig{"shared": shared, "private": newServeMCPHTTPTestServer(t)})
			writeServePreloadManifest(t, dir, "git", "mcp: [shared, absent]\n", "Skill body.")
			req := runpkg.Request{ProviderInstance: mockprovider.NewMockProvider("mock"), Cwd: dir, DeferSession: true, Skills: "all"}
			switch mode {
			case "preload":
				req.Skills = "git"
			case "isolated":
				req.Skills = "none"
				req.ChildSkill = &runpkg.SkillRunMetadata{Name: "git", MCP: []string{"shared", "absent"}}
			}
			ctx := t.Context()
			env, err := newCmdRunner(cfg, cmdRunnerOptions{ErrWriter: io.Discard}).(*cmdRunner).prepare(ctx, req, nil)
			must.NoErr(t, err)
			defer env.Close()
			rt := env.runtime
			if !env.llmReq.EnableToolDiscovery {
				t.Fatal("no discovery planner")
			}
			note := rt.systemPrompt
			switch mode {
			case "model":
				tool, ok := rt.engine.Tools().Get("activate_skill")
				if !ok {
					t.Fatal("missing skill tool")
				}
				result, err := tool.Execute(ctx, []byte(`{"name":"git"}`))
				must.NoErr(t, err)
				note = result.Content
			case "linked-direct":
				ctx = rt.skillRunContext(ctx, startResponseRunOptions{skillPeer: linkeddevices.DevicePrincipal{DeviceID: "peer"}, skillServers: []string{"shared", "private", "absent"}})
				inputs := []core.Message{{Role: core.RoleDeveloper}}
				other := &serveRuntime{}
				other.connectDirectSkill(ctx, inputs)
				if len(inputs[0].Parts) != 0 {
					t.Fatal("a nested runtime inherited the direct invocation")
				}
				rt.connectDirectSkill(ctx, inputs)
				note = inputs[0].Parts[0].Text
				if !strings.Contains(note, "private") {
					t.Fatalf("denied peer missing failure: %s", note)
				}
			}
			if !strings.Contains(note, "absent") || !strings.Contains(note, "Could not load") {
				t.Fatalf("missing warning: %s", note)
			}
			must.NoErr(t, (&serveServer{}).applyPersistedMCPSelectionLocked(ctx, "", rt))
			if got := rt.mcpManager.EnabledServers(); !slices.Equal(got, []string{"shared"}) || rt.mcpSetting != "" {
				t.Fatalf("enabled=%v manual=%q", got, rt.mcpSetting)
			}
			if err := rt.applyMCPSelectionLocked(ctx, nil); err != nil || len(rt.mcpManager.EnabledServers()) != 0 {
				t.Fatalf("manual disable: %v", err)
			}
		})
	}
}
