package serve

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func (s *serveServer) ensureVoiceHandoverStore() *voicehandover.Store {
	s.voiceHandoverOnce.Do(func() {
		if s.voiceHandover == nil {
			s.voiceHandover = voicehandover.NewStore()
		}
	})
	return s.voiceHandover
}

func (s *serveServer) voiceHandoverCapability() map[string]any {
	return voicehandover.CapabilityPayload(s.cfgRef)
}

func (s *serveServer) handleVoiceHandover(w http.ResponseWriter, r *http.Request) {
	s.ensureVoiceHandoverStore().HandleUpload(w, r, writeOpenAIError)
}

// attachDictationHandoverMessages attaches an ephemeral voice handover WAV and
// short instruction to the matching user message when the actual executing
// model supports native audio input. Missing, expired, mismatched, or
// ineligible handovers fall back silently to text-only execution.
func (s *serveServer) attachDictationHandoverMessages(
	ctx context.Context,
	runtime *serveRuntime,
	provider, model, scope, sessionID, clientMessageID, handoverID string,
	messages []core.Message,
) []core.Message {
	handoverID = strings.TrimSpace(handoverID)
	if handoverID == "" || runtime == nil || len(messages) == 0 {
		return messages
	}
	store := s.ensureVoiceHandoverStore()
	if !llm.ProviderSupportsNativeAudioInput(ctx, s.cfgRef, provider, model, runtime.provider) {
		store.Discard(handoverID)
		return messages
	}
	expectedScope := strings.TrimSpace(scope)
	if expectedScope == "" {
		expectedScope = strings.TrimSpace(sessionID)
	}
	clip, ok := store.Take(handoverID, expectedScope, clientMessageID, voicehandover.PurposeResponse)
	if !ok {
		return messages
	}
	idx := -1
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != core.RoleUser {
			continue
		}
		if clientMessageID != "" && messages[i].ClientMessageID == clientMessageID {
			idx = i
			break
		}
		if idx == -1 {
			idx = i
		}
	}
	if idx < 0 {
		return messages
	}
	out := slices.Clone(messages)
	out[idx] = core.AttachVoiceHandover(out[idx], clip.WAV, clip.DurationMS, core.VoiceHandoverInstruction)
	return out
}

// attachDictationHandoverSteer attaches an ephemeral dictation handover WAV to
// a steered user message when the active run's executing model supports native
// audio input.
func (s *serveServer) attachDictationHandoverSteer(
	ctx context.Context,
	rt *serveRuntime,
	sessionID, clientMessageID, handoverID string,
	msg core.Message,
) core.Message {
	handoverID = strings.TrimSpace(handoverID)
	if handoverID == "" || rt == nil {
		return msg
	}
	store := s.ensureVoiceHandoverStore()
	provider := runtimeProviderKey(rt)
	model := activeExecutingModel(rt)
	if !llm.ProviderSupportsNativeAudioInput(ctx, s.cfgRef, provider, model, rt.provider) {
		store.Discard(handoverID)
		return msg
	}
	clip, ok := store.Take(handoverID, sessionID, clientMessageID, voicehandover.PurposeSteer)
	if !ok {
		return msg
	}
	return core.AttachVoiceHandover(msg, clip.WAV, clip.DurationMS, core.VoiceHandoverInstruction)
}

func activeExecutingModel(rt *serveRuntime) string {
	if rt == nil {
		return ""
	}
	rt.interruptMu.Lock()
	model := ""
	if rt.activeInterrupt != nil {
		model = strings.TrimSpace(rt.activeInterrupt.model)
	}
	rt.interruptMu.Unlock()
	if model != "" {
		return model
	}
	return strings.TrimSpace(rt.defaultModel)
}
