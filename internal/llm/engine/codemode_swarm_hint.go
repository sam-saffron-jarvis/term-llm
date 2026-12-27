package engine

import (
	"context"
	"slices"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const swarmHint = "\nSubagents with shared tools and per-agent prompts: return swarm.help()"

// Advertise on this provider turn only. The registry and discovery planner
// cache their own specs; neither should retain a hint after revocation.
func (e *Engine) addSwarmHint(ctx context.Context, req *core.Request) {
	if !codemode.Available() {
		return
	}
	for i, spec := range req.Tools {
		if spec.Name != codemode.ExecToolName {
			continue
		}
		script, _ := e.tools.Get(spec.Name)
		if core.ToolOriginOf(script) != (core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: spec.Name}) || !e.IsToolAllowed(spec.Name) {
			return
		}
		for _, name := range []string{swarmSpawnName, swarmWaitName} {
			tool, _ := e.tools.Get(name)
			if core.ToolOriginOf(tool) != (core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: name}) || !e.codeModeExposure(name, tool).Allowed {
				return
			}
			if name == swarmSpawnName {
				native, ok := tool.(nativeSwarmTool)
				if !ok || !native.SwarmAvailable(ctx) {
					return
				}
			}
		}
		req.Tools = slices.Clone(req.Tools)
		req.Tools[i].Description += swarmHint
		return
	}
}
