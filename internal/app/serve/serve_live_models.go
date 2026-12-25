package serve

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
)

type liveModelResult livecontrol.ModelResult

func (r liveModelResult) encode() (string, error) {
	data, err := json.Marshal(r)
	return string(data), err
}

func (s *serveServer) liveModelControl(ctx context.Context, record *liveSession, sessionID string, request livecontrol.ModelRequest) (string, error) {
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
	current := liveModelRef{Provider: settings.provider, Model: settings.model, Label: settings.model, Effort: settings.effort}
	result := liveModelResult{Status: "listed", Current: current}
	target, effort := request.Target, request.Effort
	if request.CurrentOnly && target == "" {
		return result.encode()
	}
	effortOnly := strings.EqualFold(target, "current")
	if effortOnly {
		target = current.Provider + ":" + current.Model
	}
	query, provider := request.Query, request.Provider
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
				result.RequestedEffort = effort
				if len(matches) == 0 {
					result.Status = "not_found"
				}
			}
			return result.encode()
		}
		next = matches[0]
		if effortOnly && (next.Provider != current.Provider || next.Model != current.Model) {
			result.Status = "not_found"
			return result.encode()
		}
		if effort == "" && next.Provider == current.Provider && next.Model == current.Model {
			next.Effort = current.Effort
		}
	}
	if effort != "" && effort != "default" {
		if next.Provider != "" && len(next.Efforts) == 0 {
			next.Efforts = s.liveModelEfforts(ctx, sessionID, next)
		}
		if !slices.Contains(next.Efforts, effort) {
			result.Status = "unavailable"
			result.Reason = "That selection doesn't offer that effort. No change."
			if len(next.Efforts) > 0 {
				result.Reason += " Available efforts: " + strings.Join(next.Efforts, ", ") + "."
			}
			return result.encode()
		}
		next.Effort = effort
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
	if settings.provider != current.Provider || settings.model != current.Model || settings.effort != current.Effort {
		return current, errServeSessionBusy
	}
	sameModel := next.Provider == current.Provider && next.Model == current.Model
	if sameModel && old.defaultModel == next.Model {
		if !s.lockLiveModelBinding(record, id) {
			return current, errLiveCallEnded
		}
		defer record.mu.Unlock()
		if next.Effort != current.Effort {
			if err := old.modelPolicy.CheckWithConfig(s.cfgRef, old.agentName, next.Provider, next.PolicyModel()); err != nil {
				return current, err
			}
			if err := old.persistResponseEffortChange(ctx, id, next.Effort); err != nil {
				return current, err
			}
			current.Effort = next.Effort
		}
		record.modelChangedLocked(id, current, settings.reasoningMode)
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
	selected := liveModelRef{Provider: runtimeProviderKey(candidate), Model: candidate.defaultModel, Label: candidate.defaultModel, Effort: next.Effort}
	if selected.Model == "" || !s.offersProvider(selected.Provider) || (next.Provider != "" && (selected.Provider != next.Provider || selected.Model != next.Model)) {
		return current, errors.New("model not available")
	}
	policyModel := selected.PolicyModel()
	if err := old.modelPolicy.CheckWithConfig(s.cfgRef, old.agentName, selected.Provider, policyModel); err != nil {
		return current, err
	}
	if err := candidate.modelPolicy.CheckWithConfig(s.cfgRef, candidate.agentName, selected.Provider, policyModel); err != nil {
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
	if err := s.publishLiveModel(ctx, record, id, old, candidate, &selected, sameModel); err != nil {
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
func (s *serveServer) publishLiveModel(ctx context.Context, record *liveSession, id string, old, candidate *serveRuntime, selected *liveModelRef, sameModel bool) error {
	if !s.lockLiveModelBinding(record, id) {
		return errLiveCallEnded
	}
	defer record.mu.Unlock()
	if err := s.syncPersistedSessionRuntime(ctx, id, candidate, selected.Model, selected.Effort, "", !sameModel, "", false); err != nil {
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
	selected.Model, selected.Effort = candidate.sessionMeta.Model, candidate.sessionMeta.ReasoningEffort
	selected.Label = selected.Model
	record.modelChangedLocked(id, *selected, candidate.sessionMeta.ReasoningMode)
	return nil
}

func (record *liveSession) modelChangedLocked(id string, selected liveModelRef, mode string) {
	record.appendEventLocked("live.model_changed", map[string]any{"session_id": id, "provider": selected.Provider, "model": selected.Model, "effort": selected.Effort, "reasoning_mode": mode})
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
