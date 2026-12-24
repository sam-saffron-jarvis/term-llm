package chat

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
)

func (m *Model) bindSkillMCP(c *RuntimeSystemContext) {
	runpkg.BindSkillMCP(m.rootContext(), m.engine, c.Skills, mcp.SkillMCPFor(m.mcpManager))
	if !c.PromptFrozen {
		c.SystemPrompt = c.Skills.RefreshPreloadedInstructions(c.SystemPrompt)
	}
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
