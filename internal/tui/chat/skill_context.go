package chat

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/tools"
)

// applySkills refreshes admission-dependent prompt notes before the refreshed
// system message is persisted. A rejected module must not leave its old body in
// the prompt, and an admitted module must not retain a prompt-only warning.
func (c *RuntimeSystemContext) applySkills(eng *engine.Engine, manager *tools.ToolManager) {
	if c.ApplySkills != nil {
		c.ApplySkills(eng, manager)
	}
	c.SystemPrompt = c.Skills.RefreshPreloadedInstructions(c.SystemPrompt)
}

func (m *Model) bindSkillMCP(c *RuntimeSystemContext) {
	runpkg.BindSkillMCP(m.rootContext(), m.engine, c.Skills, mcp.SkillMCPFor(m.mcpManager))
	c.SystemPrompt = c.Skills.RefreshPreloadedInstructions(c.SystemPrompt)
}

// Run connection startup in the cancellable stream command, not the UI loop.
func (m *Model) buildSkillMessages(ctx context.Context) []core.Message {
	messages := m.buildMessagesForStream()
	if len(m.skillMCP) > 0 {
		if note := mcp.LoadSkillMCP(ctx, m.mcpManager, m.skillMCP); note != "" {
			messages = append(messages, core.RequestOnlyText(core.RoleDeveloper, note))
		}
	}
	return messages
}
