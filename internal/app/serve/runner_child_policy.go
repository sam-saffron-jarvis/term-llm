package serve

import (
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/llm/core"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/tools"
)

const delegatedUserQuestions = "Put any questions for the user in your final result for the parent to handle."

// applyRunnerChildPolicy uses host-supplied provenance, not depth: a directly
// invoked skill is also a subagent, but it may still ask the user questions.
func applyRunnerChildPolicy(settings *SessionSettings, req runpkg.Request) string {
	prompt := settings.SystemPrompt
	if req.DisableDelegation {
		settings.ExcludeTools = append(settings.ExcludeTools, tools.SpawnAgentToolName, tools.ContinueAgentToolName, tools.WaitAgentToolName, tools.ListAgentsToolName, tools.CancelAgentToolName, tools.QueueAgentToolName)
	}
	if suffix := strings.TrimSpace(req.SystemSuffix); suffix != "" {
		prompt = strings.TrimSpace(prompt) + "\n\n" + suffix
	}
	if req.IsSubagent && req.ChildKind == runpkg.ChildRunSpawnAgent {
		settings.ExcludeTools = append(settings.ExcludeTools, tools.AskUserToolName)
		prompt = strings.TrimSpace(prompt + "\n\n" + delegatedUserQuestions)
	}
	return appendChildSkillSystemContext(prompt, req.ChildSkill)
}

func runnerHasAgentOutputTool(agent *agents.Agent, platform string, excludeTools []string) bool {
	return agent != nil && agent.OutputTool.IsConfigured() && platform != runpkg.PlatformChat &&
		!slices.Contains(excludeTools, agent.OutputTool.Name)
}

func runnerToolSpecs(rt *serveRuntime, req runpkg.Request, agent *agents.Agent, toolCalls bool) ([]core.ToolSpec, error) {
	var specs []core.ToolSpec
	if toolCalls && includeConfiguredRunnerTools(req) {
		specs = rt.selectTools(nil)
	}
	// Collect configured specs before registration so the host specs enter the
	// request exactly once, even when configured tools were not selected.
	hostSpecs, err := appruntime.RegisterRunnerHostTools(rt.engine, req, agent)
	if err != nil || !toolCalls {
		return nil, err
	}
	specs = append(specs, req.ExtraTools...)
	specs = appendHostOutputToolSpec(specs, req.HostOutputTool)
	specs = append(specs, hostSpecs...)
	return filterEngineAllowedToolSpecs(specs, rt.engine), nil
}
