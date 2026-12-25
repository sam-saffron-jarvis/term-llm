package serve

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
)

type liveModelResult livecontrol.ModelResult

func (r liveModelResult) encode() (string, error) {
	data, err := json.Marshal(r)
	return string(data), err
}

func (s *serveServer) liveModelControl(ctx context.Context, record *liveSession, sessionID, target, query, provider string, currentOnly bool) (string, error) {
	if record == nil || sessionID == "" || s.store == nil || s.sessionMgr == nil || !s.liveConfig().ControlAuthorityAllowed() || record.delegationMode == liveDelegationModeClient {
		return "", errors.New("live model selection is unavailable")
	}
	if !s.lockLiveModelBinding(record, sessionID) {
		return "", errLiveCallEnded
	}
	record.mu.Unlock()
	ctx = linkedLiveContext(ctx, record)
	settings := s.persistedRuntimeSettings(ctx, sessionID, "")
	if settings.provider == "" {
		return "", errors.New("chat model unavailable")
	}
	current := liveModelRef{Provider: settings.provider, Model: settings.model, Label: settings.model}
	result := liveModelResult{Status: "listed", Current: current}
	if currentOnly && target == "" {
		return result.encode()
	}
	target = strings.TrimSpace(target)
	var next liveModelRef
	if !strings.EqualFold(target, "auto") {
		if target != "" {
			query, provider = target, ""
		}
		matches, more, exact, err := s.liveModelMatches(ctx, sessionID, query, provider, current)
		if err != nil {
			return "", errors.New("model catalog unavailable")
		}
		if target == "" || !exact || len(matches) == 0 {
			result.Matches, result.HasMore = matches, more
			if matches == nil {
				result.Matches = []liveModelRef{}
			}
			if target != "" {
				result.Status = "ambiguous"
				if len(matches) == 0 {
					result.Status = "not_found"
				}
			}
			return result.encode()
		}
		next = matches[0]
	}
	selected, err := s.switchLiveModel(ctx, record, sessionID, current, next)
	if err != nil {
		result.Status = "unavailable"
		result.Reason = "Could not select that model. No change."
		if errors.Is(err, errServeSessionBusy) {
			result.Reason = "This conversation is busy. Try again when the turn finishes."
		}
		return result.encode()
	}
	result.Status, result.Previous, result.Current = "switched", &current, selected
	return result.encode()
}

// Switch only an idle, still-bound chat. Unlike a typed model swap, a control
// turn has no new input to run. Prepare off-map and publish only after the
// durable write, so no delegation can acquire a tentative model.
func (s *serveServer) switchLiveModel(ctx context.Context, record *liveSession, id string, current, next liveModelRef) (liveModelRef, error) {
	if s.transcriptWorkActive(ctx, id) {
		return current, errServeSessionBusy
	}
	rt, _, err := s.linkedRuntimeForRequest(ctx, id)
	if err != nil {
		return current, err
	}
	m := s.sessionMgr
	old, release, err := m.lockIdleMetadataMutation(id)
	if err != nil {
		return current, err
	}
	defer release()
	if old == nil || old != rt || s.transcriptWorkActive(ctx, id) {
		return current, errServeSessionBusy
	}
	settings := s.persistedRuntimeSettings(ctx, id, "")
	if settings.provider != current.Provider || settings.model != current.Model {
		return current, errServeSessionBusy
	}
	if next.Provider == current.Provider && next.Model == current.Model && old.defaultModel == next.Model {
		if !s.lockLiveModelBinding(record, id) {
			return current, errLiveCallEnded
		}
		defer record.mu.Unlock()
		record.modelChangedLocked(id, current, settings.effort)
		return current, nil
	}
	mode := old.requestedApprovalMode()
	// Empty provider and model deliberately use the agent's new-chat defaults.
	request := serveRuntimeRequest{
		SessionID: id, Agent: old.agentName, Provider: next.Provider, Model: next.Model,
		Inputs: old.selectedSessionInputs(), swapCandidate: true, approvalMode: &mode,
		settings: old.settings, agentSkills: &old.agentSkills,
	}
	candidate, err := s.createRequestRuntime(ctx, request)
	if err != nil {
		return current, err
	}
	published := false
	defer func() {
		if !published {
			candidate.Close()
		}
	}()
	selected := liveModelRef{Provider: runtimeProviderKey(candidate), Model: candidate.defaultModel, Label: candidate.defaultModel}
	if selected.Model == "" || !s.offersProvider(selected.Provider) || (next.Provider != "" && (selected.Provider != next.Provider || selected.Model != next.Model)) {
		return current, errors.New("model not available")
	}
	if err := old.modelPolicy.CheckWithConfig(s.cfgRef, old.agentName, selected.Provider, selected.Model); err != nil {
		return current, err
	}
	if err := candidate.modelPolicy.CheckWithConfig(s.cfgRef, candidate.agentName, selected.Provider, selected.Model); err != nil {
		return current, err
	}
	if err := s.ensureRuntimeBaseDirForSession(ctx, id, candidate); err != nil {
		return current, err
	}
	if err := s.ensureRuntimeMCPForSession(ctx, id, candidate); err != nil {
		return current, err
	}
	if !old.ensurePersistedSession(ctx, id, nil) {
		return current, errServeSessionPersistence
	}
	seedRuntimeHistory(candidate, old.history, old.historyPersisted)
	candidate.search, candidate.maxTurns, candidate.forceExternalSearch = old.search, old.maxTurns, old.forceExternalSearch
	candidate.autoCompact, candidate.approvalDefault = old.autoCompact, old.approvalDefault
	if err := s.publishLiveModel(ctx, record, id, old, candidate, selected); err != nil {
		return current, err
	}
	published = true
	candidate.persistProviderState(ctx, id)
	release()
	m.retireRuntime(old)
	return selected, nil
}

// Serialize the final commit and event with live.session_changed, but never
// hold the call lock while constructing providers or loading the transcript.
func (s *serveServer) publishLiveModel(ctx context.Context, record *liveSession, id string, old, candidate *serveRuntime, selected liveModelRef) error {
	if !s.lockLiveModelBinding(record, id) {
		return errLiveCallEnded
	}
	defer record.mu.Unlock()
	if err := s.syncPersistedSessionRuntime(ctx, id, candidate, selected.Model, "", "", true, "", false); err != nil {
		return err
	}
	m := s.sessionMgr
	m.mu.Lock()
	if m.closed || m.sessions[id] != old {
		m.mu.Unlock()
		return errServeSessionManagerClosed
	}
	candidate.swapCandidate.Store(false)
	candidate.Touch()
	old.retiredInputs.Store(true)
	m.sessions[id] = candidate
	m.mu.Unlock()
	selected.Model = candidate.sessionMeta.Model
	record.modelChangedLocked(id, selected, candidate.sessionMeta.ReasoningEffort)
	return nil
}

func (record *liveSession) modelChangedLocked(id string, selected liveModelRef, effort string) {
	record.appendEventLocked("live.model_changed", map[string]any{"session_id": id, "provider": selected.Provider, "model": selected.Model, "effort": effort})
}

// On success the caller owns record.mu. Match rebindLiveSession's lock order,
// releasing the global registry before any storage work.
func (s *serveServer) lockLiveModelBinding(record *liveSession, id string) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed || s.liveSessions[record.id] != record {
		return false
	}
	record.mu.Lock()
	if record.ended || record.sessionID != id {
		record.mu.Unlock()
		return false
	}
	return true
}
