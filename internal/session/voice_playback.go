package session

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// VoicePlaybackStore only opts durable transcript stores into recording. An
// in-memory conversation must not leave microphone files behind on disk.
func VoicePlaybackStore(store Store) *SQLiteStore {
	if logger, ok := store.(*LoggingStore); ok {
		return VoicePlaybackStore(logger.Store)
	}
	s, ok := store.(*SQLiteStore)
	if !ok || s == nil || s.cfg.ReadOnly || s.cfg.Path == "" || s.cfg.Path == ":memory:" {
		return nil
	}
	return s
}

// VoiceRecordingDuration checks for a real user receipt in this transcript,
// including its compacted scrollback. A digest in text or a tool result grants
// no access. Filter in SQLite before decoding, not by loading the whole chat.
func (s *SQLiteStore) VoiceRecordingDuration(ctx context.Context, sessionID, id string) (int64, error) {
	rows, err := s.transcriptReadDB().QueryContext(ctx, `SELECT parts FROM messages
		WHERE session_id = ? AND role = 'user' AND instr(parts, ?) > 0`, sessionID, id)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, err
		}
		var msg Message
		if err := msg.SetPartsFromJSON(raw); err != nil {
			return 0, err
		}
		for _, part := range msg.Parts {
			v := part.VoiceInput
			if part.Type == core.PartVoiceInput && v != nil && v.PlaybackID == id && v.Reason == "" && (v.Source == "live" || v.Source == "dictation") && v.DurationMS > 0 {
				return v.DurationMS, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return 0, ErrNotFound
}
