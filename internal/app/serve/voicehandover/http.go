package voicehandover

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"

	transcribe "github.com/term-llm/term-llm/internal/app/transcribe"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	ScopeHeader           = "X-Term-LLM-Handover-Scope"
	ClientMessageIDHeader = "X-Term-LLM-Handover-Client-Message-ID"
	PurposeHeader         = "X-Term-LLM-Handover-Purpose"
)

// ErrorWriter writes an OpenAI-style JSON error response.
type ErrorWriter func(w http.ResponseWriter, status int, errType, message string)

// CapabilityPayload builds the /v1/capabilities voice_handover object from cfg
// and the central native-audio allowlist.
func CapabilityPayload(cfg *config.Config) map[string]any {
	out := map[string]any{
		"enabled":         true,
		"max_bytes":       MaxUploadBytes,
		"max_duration_ms": MaxDurationMS,
	}
	if cfg == nil {
		return out
	}
	defaultProvider := strings.TrimSpace(cfg.DefaultProvider)
	if defaultProvider != "" {
		out["default_provider"] = defaultProvider
		if pc, ok := cfg.Providers[defaultProvider]; ok && strings.TrimSpace(pc.Model) != "" {
			out["default_model"] = strings.TrimSpace(pc.Model)
		}
	}
	eligible := make(map[string]map[string]any)
	addProvider := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, exists := eligible[name]; exists {
			return
		}
		models := llm.NativeAudioInputModelsForConfig(cfg, name)
		if len(models) == 0 {
			return
		}
		entry := map[string]any{"models": models}
		if pc, ok := cfg.Providers[name]; ok && strings.TrimSpace(pc.Model) != "" {
			entry["default_model"] = strings.TrimSpace(pc.Model)
		}
		eligible[name] = entry
	}
	addProvider(defaultProvider)
	for name := range cfg.Providers {
		addProvider(name)
	}
	for _, builtin := range []string{"chatgpt", "openai", "agy-bin"} {
		addProvider(builtin)
	}
	if len(eligible) > 0 {
		out["eligible_providers"] = eligible
	}
	return out
}

// HandleUpload serves POST /v1/voice-handover for single-use dictation handover clips.
func (s *Store) HandleUpload(w http.ResponseWriter, r *http.Request, writeErr ErrorWriter) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	scope := strings.TrimSpace(r.Header.Get(ScopeHeader))
	clientMessageID := strings.TrimSpace(r.Header.Get(ClientMessageIDHeader))
	purpose := NormalizePurpose(r.Header.Get(PurposeHeader))
	if scope == "" || clientMessageID == "" || purpose == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "handover scope, client message id, and purpose are required")
		return
	}
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if core.AudioMediaType(contentType) == "" {
		writeErr(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported voice handover audio content type")
		return
	}

	raw, status, errMsg := readBoundedUpload(w, r)
	if status != 0 {
		writeErr(w, status, "invalid_request_error", errMsg)
		return
	}

	id, clip, err := s.Put(r.Context(), PutInput{
		Scope:           scope,
		ClientMessageID: clientMessageID,
		Purpose:         purpose,
		MediaType:       contentType,
		Raw:             raw,
	})
	if err != nil {
		switch {
		case errors.Is(err, ErrSilentAudio):
			writeHandoverJSON(w, http.StatusOK, map[string]any{"skipped": true, "reason": "silent"})
		case errors.Is(err, ErrTooLarge):
			writeErr(w, http.StatusRequestEntityTooLarge, "invalid_request_error", err.Error())
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			return
		default:
			writeErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		}
		return
	}
	writeHandoverJSON(w, http.StatusOK, map[string]any{
		"handover_id": id,
		"duration_ms": clip.DurationMS,
	})
}

// IsSilentAudioFile decodes valid audio uploads when possible and reports true
// only if the decoded audio is pure silence, preventing spurious transcriber
// hallucinations from becoming phantom user text.
func IsSilentAudioFile(ctx context.Context, path, contentType, filename string) bool {
	mediaType := core.AudioMediaType(contentType)
	if mediaType == "" {
		if detected, err := transcribe.DetectAudioMimeType(filename); err == nil {
			mediaType = core.AudioMediaType(detected)
		}
	}
	if mediaType == "" {
		return false
	}
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) == 0 {
		return false
	}
	wav, _, err := core.PrepareTransientAudio(ctx, mediaType, raw, core.MaxInputAudioBytes)
	if err != nil {
		return false
	}
	return core.IsSilentWAV(wav)
}

func readBoundedUpload(w http.ResponseWriter, r *http.Request) ([]byte, int, string) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxUploadBytes+1)
	raw, err := io.ReadAll(io.LimitReader(r.Body, MaxUploadBytes+1))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return nil, http.StatusRequestEntityTooLarge, ErrTooLarge.Error()
		}
		return nil, http.StatusBadRequest, "failed to read voice handover audio"
	}
	if len(raw) > MaxUploadBytes {
		return nil, http.StatusRequestEntityTooLarge, ErrTooLarge.Error()
	}
	return raw, 0, ""
}

func writeHandoverJSON(w http.ResponseWriter, status int, payload map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}
