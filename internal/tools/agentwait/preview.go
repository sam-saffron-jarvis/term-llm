package agentwait

import (
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools/agentdto"
)

// SpawnToolName is the tool that creates the children these tools control.
const SpawnToolName = "spawn_agent"

// Preview counts the agents a call targets. Rows never print IDs or handles;
// interactive hosts swap in the children's labels when they know them.
func Preview(name string, args json.RawMessage) string {
	if name == WaitToolName {
		a, err := DecodeArgs(args)
		if err != nil {
			return ""
		}
		count := "1 subagent"
		if n := len(a.AgentIDs); n != 1 {
			count = strconv.Itoa(n) + " subagents"
		}
		if a.Mode == "peek" || a.Mode == "watch" {
			return a.Mode + ": " + count
		}
		return count
	}
	var a ControlArgs
	if json.Unmarshal(args, &a) != nil {
		return ""
	}
	if name == ListToolName {
		return a.Status
	}
	return "subagent"
}

// SpawnPreview summarizes a spawn by template and assignment, or prompt.
func SpawnPreview(args json.RawMessage) string {
	var a agentdto.SpawnAgentArgs
	if err := json.Unmarshal(args, &a); err != nil {
		return ""
	}
	if a.AgentName == "" {
		return ""
	}
	if label := formatutil.NormalizeDisplayLabel(a.Label); label != "" {
		return fmt.Sprintf("@%s: %s", a.AgentName, label)
	}
	// Truncate prompt for preview
	prompt := a.Prompt
	if len(prompt) > 50 {
		prompt = prompt[:47] + "..."
	}
	return fmt.Sprintf("@%s: %s", a.AgentName, prompt)
}

// SpawnSpec returns the spawn_agent schema.
func SpawnSpec() core.ToolSpec {
	return core.ToolSpec{
		Name: SpawnToolName,
		Description: `Spawn a sub-agent to handle a specific task autonomously. Use this to delegate work to specialized agents that can run in parallel.

Guidelines:
- Spawn multiple agents concurrently for independent analysis tasks
- Each agent runs with its own context and tools
- The wait budget never limits execution. If the child is still working, follow its next hint. Keep doing non-overlapping work, yield for a supported wake, or block with wait_agent. Do not sleep, poll, or spawn a duplicate.
- Use descriptive prompts that give the agent clear objectives
- Only set model when the user explicitly asks for a specific model/provider, and use exact provider:model format`,
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"agent_name": map[string]any{
					"type":        "string",
					"description": "Name of the agent to spawn (e.g., 'developer', 'codebase', 'web-researcher'). Use 'codebase' for local source code questions; 'web-researcher' for external web research only.",
				},
				"prompt": map[string]any{
					"type":        "string",
					"description": "The task or prompt for the sub-agent to execute",
				},
				"timeout": map[string]any{
					"type":        "integer",
					"description": "Deprecated alias for wait; never cancels the child",
					"minimum":     0,
					"maximum":     3600,
				},
				"wait":             map[string]any{"type": "integer", "description": "Seconds to wait before detaching; 0 returns immediately (default 300)", "minimum": 0, "maximum": 3600},
				"notify_when_done": map[string]any{"type": "boolean", "description": "Wake the parent eagerly on supported web and terminal-chat hosts, even while siblings run. Persists across continuation; ignored on other hosts."},
				"cwd":              map[string]any{"type": "string", "description": "Optional existing child working directory; relative paths resolve against the parent's current working directory. Access still requires normal workspace approval."},
				"label":            map[string]any{"type": "string", "maxLength": formatutil.MaxDisplayLabelRunes, "description": "Optional short user-visible assignment describing the work, not the template or model. Labels can repeat; address children only by returned handles or IDs."},
				"model": map[string]any{
					"type":        "string",
					"description": "Optional model override in provider:model format. Use an exact model ID or a supported provider shorthand. If omitted, the sub-agent uses its configured/default model.",
					"pattern":     `^[^:\s]+:\S+$`,
				},
			},
			"required":             []string{"agent_name", "prompt"},
			"additionalProperties": false,
		},
	}
}
