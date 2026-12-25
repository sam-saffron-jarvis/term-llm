package serve

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

func (s *serveServer) attachVoiceClip(ctx context.Context, msg core.Message, clip voicehandover.Clip, instruction string, save bool) core.Message {
	msg.VoiceInput.DurationMS = clip.DurationMS
	if s.ownerWebHistory(ctx, save) && session.VoicePlaybackStore(s.store) != nil && ctx.Err() == nil {
		msg.VoiceInput.PlaybackID, msg.CommitVoicePlayback = clip.StageRecording()
	}
	return core.AttachVoiceHandover(msg, clip.WAV, clip.DurationMS, instruction)
}

var playbackKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (s *serveServer) handleVoicePlayback(w http.ResponseWriter, r *http.Request, sessionID, id string) {
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if !s.ownerWebHistory(r.Context(), true) {
		http.Error(w, "owner access required", http.StatusForbidden)
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	store := session.VoicePlaybackStore(s.store)
	if store == nil || !playbackKey.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	duration, err := store.VoiceRecordingDuration(r.Context(), sessionID, id)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	wav, err := voicehandover.ReadRecording(r.Context(), id, duration)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", core.WAVMediaType)
	http.ServeContent(w, r, "voice.wav", time.Time{}, bytes.NewReader(wav))
}

// The Web runtime may write a new transcript snapshot after a restart, undo or
// model change. Preserve the same display metadata as the original turn, never
// reconstruct audio or add a receipt to provider-facing message parts.
func webHistoryMessages(rows []session.Message) []core.Message {
	out := make([]core.Message, len(rows))
	for i := range rows {
		out[i] = rows[i].ToLLMMessage()
		if out[i].Role != core.RoleUser {
			continue
		}
		for _, part := range rows[i].Parts {
			if part.Type == core.PartVoiceInput {
				out[i].VoiceInput = part.VoiceInput
				break
			}
		}
	}
	return out
}

func commitVoicePlaybacks(messages []core.Message) {
	for i := range messages {
		if commit := messages[i].CommitVoicePlayback; commit != nil && messages[i].Role == core.RoleUser {
			commit()
		}
	}
}
