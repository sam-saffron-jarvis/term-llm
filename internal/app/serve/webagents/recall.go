package webagents

import (
	"context"
	"slices"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools/sessionrecall"
)

// PersonalHistoryAgents snapshots host configuration only for owner Web requests.
func PersonalHistoryAgents(cfg *config.Config, owner bool) []string {
	if cfg == nil || !owner {
		return nil
	}
	return slices.Clone(cfg.Web.SessionHistoryAgents)
}

// BindRecall checks the trusted registry identity against the agent actually
// running. The returned flag is also used to guard guidance into this turn.
// Neither a YAML display name nor a requested tool alone authorizes history.
func BindRecall(ctx context.Context, store session.Store, req core.Request, agent, identity string, grants []string) (context.Context, bool) {
	private := store != nil && agent != "" && identity == agent && slices.Contains(grants, identity) && slices.ContainsFunc(req.Tools, recallTool)
	if !private {
		identity = ""
	}
	return sessionrecall.Bind(ctx, store, req.SessionID, identity), private
}

func recallTool(t core.ToolSpec) bool {
	return t.Name == core.SessionSearchToolName || t.Name == core.SessionReadToolName
}
