package promptctx

import (
	"context"
	"os"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/tools"
)

// Context holds the active system prompt and skill binding for a chat runtime.
type Context struct {
	SystemPrompt string
	ApplySkills  func(engine *engine.Engine, toolMgr *tools.ToolManager)
	Skills       *skills.Setup
	PromptFrozen bool
}

// ApplySkillsTo refreshes skill registrations and admission-dependent preload
// instructions unless the prompt window is frozen.
func (c *Context) ApplySkillsTo(eng *engine.Engine, manager *tools.ToolManager) {
	if c.ApplySkills != nil {
		c.ApplySkills(eng, manager)
	}
	if !c.PromptFrozen {
		c.SystemPrompt = c.Skills.RefreshPreloadedInstructions(c.SystemPrompt)
	}
}

// CompactionFunc wraps host compaction persistence to re-render and pin the
// next prompt window atomically.
type CompactionFunc func(
	ctx context.Context,
	store session.Store,
	sess *session.Session,
	full []session.Message,
	result *engine.CompactionResult,
	overridden bool,
	overridePrompt string,
) ([]session.Message, int, *session.Session, string, bool, error)

// CarryPinnedHandoverPath carries an explicit globally rooted handover path
// across directory refreshes without guessing from directory matches.
func CarryPinnedHandoverPath(oldPrompt, candidatePrompt string) string {
	oldPath, oldPinned := session.ResolvePinnedHandoverPath(oldPrompt)
	candidatePath, candidatePinned := session.ResolvePinnedHandoverPath(candidatePrompt)
	if !oldPinned || oldPath == "" || !candidatePinned || candidatePath == "" || oldPath == candidatePath {
		return candidatePrompt
	}
	return strings.ReplaceAll(candidatePrompt, candidatePath, oldPath)
}

// RuntimeRollbackBase selects the directory to restore if a worktree/directory
// switch fails midway.
func RuntimeRollbackBase(baseDir, sessionCWD string) string {
	if baseDir = strings.TrimSpace(baseDir); baseDir != "" {
		return baseDir
	}
	if sessionCWD = strings.TrimSpace(sessionCWD); sessionCWD != "" {
		return sessionCWD
	}
	cwd, _ := os.Getwd()
	return cwd
}
