package voicehandover

import (
	"bytes"
	"context"
	"log"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/uploadstore"
)

// A distinct envelope keeps mic recordings separate from provider-replayable
// tool WAVs in the private transcript blob store. Never expose the original
// container (which may also have metadata or non-audio tracks) to the browser.
const recordingPrefix = "voice-input/1\x00"

// StageRecording prepares an immutable receipt without writing a clip that
// could still be cancelled or refused. The once function releases its capture
// after the first committed write; subsequent snapshots never publish again.
func (c Clip) StageRecording() (string, func()) {
	raw := c.compressed
	if c.mediaType == core.WAVMediaType {
		raw = c.WAV
	}
	if len(raw) == 0 || len(raw) > MaxUploadBytes || c.mediaType == "" {
		return "", nil
	}
	header := recordingPrefix + c.mediaType + "\x00"
	payload := make([]byte, len(header)+len(raw))
	copy(payload, header)
	copy(payload[len(header):], raw)
	return uploadstore.AudioBlobDigest(payload), sync.OnceFunc(func() {
		// A disk error can make playback unavailable, never fail the message.
		if _, err := uploadstore.StoreAudioBlob(payload); err != nil {
			log.Print("[serve] could not save voice playback")
		}
	})
}

// ReadRecording applies the same bounded decode as the model handover. This
// also lets Safari play WebM and Chromium play MP4/Opus regardless of which
// browser made the recording. Do not put microphone data in the upload cache.
func ReadRecording(ctx context.Context, id string, durationMS int64) ([]byte, error) {
	payload, err := uploadstore.ReadAudioBlob(id, MaxUploadBytes+64)
	if err != nil {
		return nil, err
	}
	payload, ok := bytes.CutPrefix(payload, []byte(recordingPrefix))
	if !ok {
		return nil, ErrUnsupportedMedia
	}
	kind, raw, ok := bytes.Cut(payload, []byte{0})
	if !ok || len(kind) > 32 {
		return nil, ErrUnsupportedMedia
	}
	clip, err := PrepareClip(ctx, string(kind), raw)
	if err != nil {
		return nil, err
	}
	if clip.DurationMS != durationMS {
		return nil, ErrUnsupportedMedia
	}
	return clip.WAV, nil
}
