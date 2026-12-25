package serve

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session"
)

type liveModelRef = modelcatalog.LiveRef

func (s *serveServer) liveModelMatches(ctx context.Context, sessionID, query, provider string, current liveModelRef) ([]liveModelRef, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	cfg := s.currentConfig()
	if cfg == nil {
		return nil, false, false, errors.New("configuration unavailable")
	}
	policy, agentName, err := s.liveModelSessionPolicy(ctx, cfg, sessionID)
	if err != nil {
		return nil, false, false, err
	}
	var eligible []string
	for _, p := range s.offeredProviders() {
		if p.Routing != "proxy_unavailable" && p.Routing != "proxy_blocked" && llm.ProviderUnavailableError(cfg, p.Name) == nil {
			eligible = append(eligible, p.Name)
		}
	}
	scoped, modelQuery, ok := modelcatalog.ScopeLiveQuery(cfg, eligible, query, provider)
	if !ok || len(scoped) == 0 {
		return nil, false, false, nil
	}
	recent, now := s.liveModelRecent(ctx, cfg), time.Now()
	var candidates []modelcatalog.LiveCandidate
	for _, p := range scoped {
		opts, _ := s.mentionSearch.ModelOptions(s, p, false, now)
		if pc := cfg.Providers[p]; config.InferProviderType(p, pc.Type) == config.ProviderTypeAgyBin && len(pc.Models) == 0 && len(s.cachedMentionModels(p, now)) == 0 && (len(opts) == 0 || (len(opts) == 1 && llm.IsModelOrEffortVariantForConfig(cfg, p, strings.TrimSpace(pc.Model), opts[0].ID))) {
			discCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
			if listed, _, err := s.listModels(discCtx, p, false); err == nil && len(listed) > 0 {
				opts = llm.MentionModelOptions(cfg, p, listed)
			}
			cancel()
		}
		candidates = modelcatalog.AppendLiveCandidates(candidates, cfg, p, opts, policy, agentName, current.Provider, recent)
	}
	matches, more, exact := modelcatalog.MatchLive(cfg, candidates, eligible, modelQuery)
	return matches, more, exact, nil
}

func (s *serveServer) liveModelSessionPolicy(ctx context.Context, cfg *config.Config, sessionID string) (policy modelpolicy.Policy, agentName string, err error) {
	if sessionID != "" && s.store != nil {
		var sess *session.Session
		if sess, err = s.store.Get(ctx, sessionID); err != nil {
			return policy, "", err
		}
		if sess != nil {
			if policy, err = s.sessionModelPolicy(sess); err != nil {
				return policy, "", err
			}
			agentName = strings.TrimSpace(sess.Agent)
		}
	}
	if sessionID != "" && s.sessionMgr != nil {
		if rt, ok := s.sessionMgr.Get(sessionID); ok && rt != nil {
			policy, agentName = policy.Append(rt.modelPolicy), cmp.Or(agentName, strings.TrimSpace(rt.agentName))
		}
	}
	if agentName == "" && strings.TrimSpace(s.cfg.agentName) != "" {
		agentName = strings.TrimSpace(s.cfg.agentName)
		agent, err := appruntime.LoadPersistedAgent(agentName, cfg)
		if err != nil {
			return policy, "", err
		}
		if agent != nil && len(agent.AllowedModels) > 0 {
			policy = policy.With(agent.Name, agent.AllowedModels)
		}
	}
	return policy, agentName, nil
}

func (s *serveServer) liveModelRecent(ctx context.Context, cfg *config.Config) map[string]int {
	var sessions [][2]string
	if s.store != nil {
		if list, err := s.store.List(ctx, session.ListOptions{Limit: 20}); err == nil {
			for _, sess := range list {
				sessions = append(sessions, [2]string{cmp.Or(strings.TrimSpace(sess.ProviderKey), strings.TrimSpace(sess.Provider), strings.TrimSpace(cfg.DefaultProvider)), sess.Model})
			}
		}
	}
	return modelcatalog.BuildRecentRanks(sessions)
}
