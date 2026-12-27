package runtime

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/tooldiscovery"
	"github.com/term-llm/term-llm/internal/tools"
)

// ValidateRunnerEngine checks whether the request can reuse an existing engine.
func ValidateRunnerEngine(req runpkg.Request) error {
	if req.ChildKind == runpkg.ChildRunCommitRecovery && (req.ProviderInstance != nil || req.Engine != nil) {
		return fmt.Errorf("push recovery requires its own isolated provider and engine")
	}
	if len(req.HostTools) != 0 && req.Engine != nil {
		return fmt.Errorf("host tools require a fresh engine")
	}
	return nil
}

// RegisterRunnerHostTools installs caller-owned tools on one fresh engine.
func RegisterRunnerHostTools(eng *engine.Engine, req runpkg.Request, agent *agents.Agent) ([]core.ToolSpec, error) {
	if len(req.HostTools) == 0 {
		return nil, nil
	}

	// Some tools may have a configured name or a provider spec without a
	// corresponding registry entry. Reserve those names as well.
	reserved := make(map[string]struct{})
	for _, spec := range req.ExtraTools {
		reserved[spec.Name] = struct{}{}
	}
	if req.HostOutputTool != nil {
		reserved[strings.TrimSpace(req.HostOutputTool.Name)] = struct{}{}
	}

	specs := make([]core.ToolSpec, 0, len(req.HostTools))
	for _, tool := range req.HostTools {
		if tool == nil {
			return nil, fmt.Errorf("cannot register a nil host tool")
		}
		spec := tool.Spec()
		if _, exists := reserved[spec.Name]; exists || RunnerReservedToolName(agent, spec.Name) {
			return nil, fmt.Errorf("host tool %q conflicts with a reserved or configured tool name", spec.Name)
		}
		if _, exists := eng.Tools().Get(spec.Name); exists {
			return nil, fmt.Errorf("host tool %q conflicts with an already registered tool", spec.Name)
		}
		if err := eng.RegisterTool(tool); err != nil {
			return nil, fmt.Errorf("register host tool %q: %w", spec.Name, err)
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

// RunnerReservedToolName checks static collisions before provider startup.
func RunnerReservedToolName(agent *agents.Agent, name string) bool {
	if agent != nil {
		if name == agent.OutputTool.Name {
			return true
		}
		for _, custom := range agent.Tools.Custom {
			if custom.Name == name {
				return true
			}
		}
	}
	switch name {
	case core.WebSearchToolName, core.ReadURLToolName, core.SuggestCommandsToolName, tooldiscovery.ToolSearchName:
		return true
	}
	_, builtin := tools.ToolSpec(name)
	return builtin
}
