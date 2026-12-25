package serve

import (
	"context"
	"encoding/json"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// startDelegatedRun starts one host-owned turn in sessionID: the delegation
// itself, or a continuation carrying page tool results. Both run with the call's
// live context and offer the same page tools.
func (d *serveLiveDelegator) startDelegatedRun(runtime *serveRuntime, sessionID, previousResponseID string, messages []core.Message, tools []json.RawMessage, expectedLatest ...string) (*responseRun, error) {
	s := d.server
	req := s.buildResponsesLLMRequest(responsesCreateRequest{Model: runtime.defaultModel, Tools: tools}, runtime, sessionID, true)
	options := startResponseRunOptions{
		previousResponseID: previousResponseID, uiSession: true, live: d.live,
		notificationTurn: s.notifications.TurnAdmission(s, context.Background(), messages, previousResponseID),
		clientToolRunner: d.inlinePageToolRunner(runtime, sessionID, tools),
	}
	if len(expectedLatest) > 0 {
		expected := expectedLatest[0]
		options.admissionCheck = func() bool {
			return d.previousResponseID(context.Background(), runtime, sessionID) == expected
		}
	}
	options.runtimeSetup = func(req *core.Request) error {
		if d.live != nil {
			runtime.liveContext = d.live.executionContextFor(sessionID)
		}
		return nil
	}
	run, err := s.startResponseRun(runtime, true, false, messages, req, sessionID, options)
	if err != nil {
		return nil, err
	}
	if d.live != nil {
		d.live.touch()
	}
	return run, nil
}

// Live has no browser-supplied effort. Read it once after the session pin,
// before run metadata is built, so an effort-only change cannot slip between
// selection and admission. Page-tool continuations use the same path.
func (s *serveServer) applyLiveReasoning(call *liveSession, runtime *serveRuntime, id string, req *core.Request) {
	if call == nil {
		return
	}
	provider := runtimeProviderKey(runtime)
	settings := s.persistedRuntimeSettings(context.Background(), id, provider)
	base, _ := normalizeProviderModelEffort(provider, req.Model, "")
	if settings.provider != provider || settings.model != base || base == "" {
		return
	}
	req.Model, req.ReasoningEffort = settings.model, settings.effort
	if settings.reasoningMode != "" {
		if req.Responses == nil {
			req.Responses = &core.ResponsesOptions{}
		}
		req.Responses.ReasoningMode = settings.reasoningMode
	}
}
