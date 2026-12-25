package serve

import (
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/modelcatalog"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
)

type liveModelRef = modelcatalog.LiveRef

func (s *serveServer) liveCatalog(id string) modelcatalog.LiveCatalog {
	return modelcatalog.LiveCatalog{
		Config: s.currentConfig(), Store: s.store, SessionID: id, DefaultAgent: s.cfg.agentName,
		SessionPolicy: s.sessionModelPolicy, Providers: s.offeredProviders, Cached: s.cachedMentionModels, List: s.listModels,
		Options: func(p string, now time.Time) []core.ModelMentionOption {
			opts, _ := s.mentionSearch.ModelOptions(s, p, false, now)
			return opts
		},
		RuntimePolicy: func() (modelpolicy.Policy, string) {
			if s.sessionMgr != nil {
				if rt, ok := s.sessionMgr.Get(id); ok && rt != nil {
					return rt.modelPolicy, rt.agentName
				}
			}
			return modelpolicy.Policy{}, ""
		},
	}
}
