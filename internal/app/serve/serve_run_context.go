package serve

import (
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/webagents"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

// prepareRunContext binds platform-owned context values and normalizes the
// provider runtime identity. Cancellation remains owned by runOnce.
func (rt *serveRuntime) prepareRunContext(ctx context.Context, collaboration tools.CollaborativeShellRunBinding, req *core.Request) (context.Context, string, string) {
	if rt.toolMgr != nil && rt.toolMgr.Registry != nil {
		ctx = tools.ContextWithCollaborativeShellRunBinding(ctx, collaboration)
	}
	askUser := rt.askUserFunc
	if askUser == nil {
		switch rt.platform {
		case "", "web":
			askUser = rt.awaitAskUser
		case "jobs":
			// Keep the tool exposed, but report unavailable input without
			// implying a user answered when no user is present.
			askUser = func(context.Context, []tools.AskUserQuestion) ([]tools.AskUserAnswer, error) {
				return nil, fmt.Errorf("ask_user is unavailable in this background context because no user is present to answer. No answer or selection was made.")
			}
		case "telegram":
			platform := rt.platform
			askUser = func(context.Context, []tools.AskUserQuestion) ([]tools.AskUserAnswer, error) {
				return nil, fmt.Errorf("ask_user is not available on %s sessions", platform)
			}
		}
	}
	if askUser != nil {
		ctx = tools.ContextWithAskUserUIFunc(ctx, askUser)
	}
	if rt.platform == "web" {
		if rt.completionWake != nil {
			ctx = tools.ContextWithAgentCompletionWake(ctx, rt.completionWake)
		}
		if callback := rt.subagentProgressCallback(); callback != nil {
			ctx = tools.ContextWithSubagentEventCallback(ctx, callback)
		}
		if strings.TrimSpace(req.SessionID) != "" {
			origin := tools.QueueAgentOriginContext{Origin: tools.QueueAgentOriginWeb, SessionID: req.SessionID}
			if run := responseRunFromContext(ctx); run != nil {
				origin.ResponseID = run.id
			}
			ctx = tools.ContextWithQueueAgentOrigin(ctx, origin)
		}
	}
	model, effort := strings.TrimSpace(req.Model), strings.TrimSpace(req.ReasoningEffort)
	if model == "" {
		model = strings.TrimSpace(rt.defaultModel)
	}
	model, effort = normalizeProviderModelEffort(runtimeProviderKey(rt), model, effort)
	if model != "" {
		req.Model = model
	}
	req.ReasoningEffort = effort
	if rt.sessionMeta != nil && rt.sessionMeta.ID == req.SessionID {
		req.CacheRoutingID = rt.sessionMeta.CacheRoutingID
	}
	return ctx, model, effort
}

// runnerCacheRoutingID prefers persisted metadata. A deferred-session caller
// such as the TUI supplies its own metadata instead.
func runnerCacheRoutingID(sess *session.Session, callerRoutingID string) string {
	if sess != nil {
		return sess.CacheRoutingID
	}
	return callerRoutingID
}

// Only the owner's interactive Web path admits this grant. uiSession alone
// also includes notifications, linked devices, live delegates and wake-ups.
func (s *serveServer) personalHistoryAgents(ctx context.Context, interactive bool) []string {
	return webagents.PersonalHistoryAgents(s.cfgRef, interactive && s.cfg.ui && linkedRuntimePrincipal(ctx).DeviceID == "")
}

func (rt *serveRuntime) bindRunRecall(ctx context.Context, req core.Request, shared bool) (context.Context, bool) {
	if rt.store == nil && rt.borrowedEngine {
		return ctx, false // ask/TUI own persistence
	}
	var grants []string
	run := responseRunFromContext(ctx)
	if rt.platform == "web" && !shared && run != nil && run.sessionID == req.SessionID && run.linkedDeviceID == "" && run.activeParent == nil {
		grants = run.personalHistoryAgents
	}
	return webagents.BindRecall(ctx, rt.store, req, rt.agentName, rt.mcpIdentity, grants)
}
