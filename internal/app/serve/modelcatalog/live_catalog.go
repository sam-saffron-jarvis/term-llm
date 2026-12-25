package modelcatalog

import (
	"cmp"
	"context"
	"errors"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/providers"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session"
)

// LiveCatalog binds one chat's policy and the Web host's discovery callbacks.
// A current-only check needs none of these reads.
type LiveCatalog struct {
	Config                  *config.Config
	Store                   session.Store
	SessionID, DefaultAgent string
	SessionPolicy           func(*session.Session) (modelpolicy.Policy, error)
	RuntimePolicy           func() (modelpolicy.Policy, string)
	Providers               func() []providers.Info
	Options                 func(string, time.Time) []core.ModelMentionOption
	Cached                  func(string, time.Time) []core.ModelInfo
	List                    func(context.Context, string, bool) ([]core.ModelInfo, string, error)
}

func (s LiveCatalog) Matches(ctx context.Context, query, provider string, current LiveRef) ([]LiveRef, bool, bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, false, false, err
	}
	cfg := s.Config
	if cfg == nil {
		return nil, false, false, errors.New("configuration unavailable")
	}
	policy, agentName, err := s.policy(ctx, cfg)
	if err != nil {
		return nil, false, false, err
	}
	var eligible []string
	for _, p := range s.Providers() {
		if p.Routing != "proxy_unavailable" && p.Routing != "proxy_blocked" && llm.ProviderUnavailableError(cfg, p.Name) == nil {
			eligible = append(eligible, p.Name)
		}
	}
	scoped, modelQuery, ok := ScopeLiveQuery(cfg, eligible, query, provider)
	if !ok || len(scoped) == 0 {
		return nil, false, false, nil
	}
	recent, now := s.recent(ctx, cfg), time.Now()
	// Bare names use local/cached catalogs. Only a named provider may trigger
	// remote discovery, and only if its local catalog cannot settle the request.
	explicit := len(scoped) == 1 && (provider != "" || strings.HasPrefix(strings.ToLower(strings.TrimSpace(query)), strings.ToLower(scoped[0])+":"))
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var candidates []LiveCandidate
	for _, p := range scoped {
		opts := s.Options(p, now)
		pc := cfg.Providers[p]
		localACP := config.InferProviderType(p, pc.Type) == config.ProviderTypeAgyBin && len(pc.Models) == 0 && len(s.Cached(p, now)) == 0
		if localACP && (len(opts) == 0 || len(opts) == 1 && llm.IsModelOrEffortVariantForConfig(cfg, p, pc.Model, opts[0].ID)) {
			if listed, _, err := s.List(ctx, p, false); err == nil && len(listed) > 0 {
				opts = llm.MentionModelOptions(cfg, p, listed)
			}
			explicit = false // Do not repeat discovery on an empty result.
		}
		candidates = AppendLiveCandidates(candidates, cfg, p, opts, policy, agentName, current.Provider, recent)
	}
	matches, more, exact := MatchLive(cfg, candidates, eligible, modelQuery)
	if explicit && !exact && len(cfg.Providers[scoped[0]].Models) == 0 {
		p := scoped[0]
		if rows, _, err := s.List(ctx, p, false); err == nil && len(rows) > 0 {
			opts := llm.MentionModelOptions(cfg, p, rows)
			refreshed := AppendLiveCandidates(nil, cfg, p, opts, policy, agentName, current.Provider, recent)
			matches, more, exact = MatchLive(cfg, refreshed, eligible, modelQuery)
		}
	}
	return matches, more, exact, nil
}

func (s LiveCatalog) policy(ctx context.Context, cfg *config.Config) (policy modelpolicy.Policy, agentName string, err error) {
	if s.SessionID != "" && s.Store != nil {
		var sess *session.Session
		if sess, err = s.Store.Get(ctx, s.SessionID); err != nil {
			return policy, "", err
		}
		if sess != nil {
			if policy, err = s.SessionPolicy(sess); err != nil {
				return policy, "", err
			}
			agentName = strings.TrimSpace(sess.Agent)
		}
	}
	if s.SessionID != "" {
		extra, name := s.RuntimePolicy()
		policy, agentName = policy.Append(extra), cmp.Or(agentName, strings.TrimSpace(name))
	}
	if agentName == "" && strings.TrimSpace(s.DefaultAgent) != "" {
		agentName = strings.TrimSpace(s.DefaultAgent)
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

func (s LiveCatalog) recent(ctx context.Context, cfg *config.Config) map[string]int {
	var sessions [][2]string
	if s.Store != nil {
		if list, err := s.Store.List(ctx, session.ListOptions{Limit: 20}); err == nil {
			for _, sess := range list {
				sessions = append(sessions, [2]string{cmp.Or(strings.TrimSpace(sess.ProviderKey), strings.TrimSpace(sess.Provider), strings.TrimSpace(cfg.DefaultProvider)), sess.Model})
			}
		}
	}
	return BuildRecentRanks(sessions)
}

// An allowlisted ID may be known locally before its effort metadata is cached.
// Fetch only the chosen provider, and never substitute another model.
func (s LiveCatalog) Efforts(ctx context.Context, ref LiveRef) []string {
	cfg := s.Config
	if cfg == nil || len(cfg.Providers[ref.Provider].Models) > 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rows, _, err := s.List(ctx, ref.Provider, false)
	if err != nil {
		return nil
	}
	policy, name, err := s.policy(ctx, cfg)
	if err != nil {
		return nil
	}
	for _, opt := range llm.MentionModelOptions(cfg, ref.Provider, rows) {
		if opt.ID == ref.Model {
			return LiveEfforts(cfg, ref.Provider, opt, policy, name)
		}
	}
	return nil
}
