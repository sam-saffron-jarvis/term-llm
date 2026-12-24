package serve

import (
	"log"
	"net/http"
	"path/filepath"
	"slices"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/app/serve/agentcatalog"
	"github.com/term-llm/term-llm/internal/app/serve/webagents"
	"github.com/term-llm/term-llm/internal/config"
)

// handleAgentCatalog serves the Web UI's /agents catalog.
func (s *serveServer) handleAgentCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	// Reconnecting tabs need only the immutable picker snapshot. Loading the
	// catalog parses every agent definition, prompt and include from disk.
	catalog := agentcatalog.Response{Agents: []agentcatalog.Entry{}}
	if !s.cfg.ui || r.URL.Query().Get("view") != "choices" {
		var err error
		catalog, err = agentcatalog.List(s.currentConfig())
		if err != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", err.Error())
			return
		}
	}
	if s.cfg.ui {
		choices := s.currentAgentChoices()
		catalog.Selectable = &choices.Names
		catalog.ApprovalActions = choices.ApprovalActions
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writeJSON(w, http.StatusOK, catalog)
}

func (s *serveServer) currentAgentChoices() webagents.ChoiceSnapshot {
	if choices := s.agentChoices.Load(); choices != nil {
		return *choices
	}
	if s.cfg.agentName != "" || s.cfg.agentNames == nil {
		return webagents.ChoiceSnapshot{Names: []string{}}
	}
	return webagents.ChoiceSnapshot{Names: s.cfg.agentNames}
}

func (s *serveServer) installAgentChoices(names []string) {
	if s.cfg.ui && s.cfg.agentName == "" && s.cfgRef != nil {
		s.agentChoices.Initialize(names, s.cfgRef, s.cfg.agentTools, s.cfg.agentToolsSet)
	}
}

func (s *serveServer) agentAvailable(name string) bool {
	if s.cfg.agentName != "" {
		return name == s.cfg.agentName
	}
	return slices.Contains(s.currentAgentChoices().Names, name)
}

func (s *serveServer) appendAgentGlobals(head string) string {
	return webagents.AppendGlobals(head, s.cfg.agentName, s.cfg.webAgents, s.currentAgentChoices())
}

func webDefaultAgentOverride(opts *Options, flags FlagState) *string {
	if flags.DefaultAgent {
		return &opts.DefaultAgent
	}
	return nil
}

// Invalidate lazily only when runtime-affecting agent files changed. Prompt-only
// edits (system.md or included prompt documents) keep existing sessions
// warm without forcing a continuation reset or runtime rebuild.
func (s *serveServer) agentFilesChanged(saved agents.AgentFilesSaved) {
	if !saved.PromptOnly {
		inputs := ProcessSessionInputs()
		inputs.AgentChanged(saved.Name)
		if pin := s.cfg.agentName; agents.IsAgentPath(pin) {
			if root, err := agents.GetUserAgentsDir(); err == nil && sameServePath(pin, filepath.Join(root, saved.Name)) {
				inputs.AgentChanged(pin)
			}
		}
	}
	if s.cfg.ui && s.cfg.agentName == "" && s.currentConfig() != nil {
		if err := s.agentChoices.Refresh(s.currentConfig(), s.cfg.agentTools, s.cfg.agentToolsSet); err != nil {
			log.Printf("[serve] refresh Web UI agents: %v", err)
		}
	}
	s.publishEvent(serveEventInput{Type: serveEventAgentsChanged})
}

func (s *serveServer) currentConfig() *config.Config { return s.liveCfg.Current(s.cfgRef) }

func (s *serveServer) agentPreferencesHandler() http.HandlerFunc {
	return agentcatalog.PreferencesHandlerFor(&s.liveCfg, s.cfgRef, func(name string) {
		s.agentFilesChanged(agents.AgentFilesSaved{Name: name})
	})
}
