package voicehandover

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	// MaxUploadBytes bounds a compressed handover speech clip uploaded by the browser.
	MaxUploadBytes = 8 << 20
	// MaxDecodedBytes bounds the normalized 24 kHz mono PCM16 WAV for one handover clip.
	MaxDecodedBytes = 16 << 20
	// MaxDurationMS bounds one handover clip to 3 minutes of speech.
	MaxDurationMS int64 = 180_000
	// MaxEntries bounds concurrent pending dictation clips held in memory.
	MaxEntries = 32
	// MaxTotalBytes bounds aggregate original and decoded bytes held in memory across all pending clips.
	MaxTotalBytes = 32 << 20
	// EntryTTL bounds how long an unconsumed dictation clip stays in memory.
	EntryTTL = 60 * time.Second

	PurposeResponse = "response"
	PurposeSteer    = "steer"
)

var (
	ErrSilentAudio      = errors.New("voice handover audio is silent")
	ErrTooLarge         = errors.New("voice handover audio exceeds size limit")
	ErrTooLong          = errors.New("voice handover audio exceeds duration limit")
	ErrEmptyAudio       = errors.New("voice handover audio is empty")
	ErrUnsupportedMedia = errors.New("unsupported voice handover audio format")
)

// Clip is a validated, normalized, non-silent WAV handover clip.
type Clip struct {
	WAV        []byte
	DurationMS int64
	// Keep the compressed original only until attachment. For WAV, reuse WAV itself.
	compressed []byte
	mediaType  string
}

func (c Clip) size() int { return len(c.WAV) + len(c.compressed) }

// PrepareClip normalizes compressed or WAV input via core.PrepareTransientAudio, enforces
// handover size/duration limits, and rejects silent recordings.
func PrepareClip(ctx context.Context, mediaType string, raw []byte) (Clip, error) {
	if len(raw) == 0 {
		return Clip{}, ErrEmptyAudio
	}
	if len(raw) > MaxUploadBytes {
		return Clip{}, ErrTooLarge
	}
	canonical := core.AudioMediaType(mediaType)
	if canonical == "" {
		return Clip{}, ErrUnsupportedMedia
	}
	wav, durationMS, err := core.PrepareTransientAudio(ctx, canonical, raw, MaxDecodedBytes)
	if err != nil {
		return Clip{}, err
	}
	if durationMS <= 0 {
		return Clip{}, ErrEmptyAudio
	}
	if durationMS > MaxDurationMS {
		return Clip{}, ErrTooLong
	}
	if core.IsSilentWAV(wav) {
		return Clip{}, ErrSilentAudio
	}
	clip := Clip{WAV: wav, DurationMS: durationMS, mediaType: canonical}
	if canonical != core.WAVMediaType {
		clip.compressed = raw
	}
	return clip, nil
}

// PutInput binds a prepared dictation clip to one logical submission.
type PutInput struct {
	Scope           string // sessionID for existing sessions/steering, or draftID for new chats
	ClientMessageID string
	Purpose         string
	MediaType       string
	Raw             []byte
}

type storedEntry struct {
	id              string
	scope           string
	clientMessageID string
	purpose         string
	clip            Clip
	expiresAt       time.Time
	cleanup         *time.Timer
}

// Store holds bounded, short-lived, single-use dictation handover clips purely
// in memory. Nothing is ever written to disk, SQLite, uploads, or logs.
type Store struct {
	mu         sync.Mutex
	entries    map[string]*storedEntry
	order      []string
	totalBytes int64
	now        func() time.Time
	ttl        time.Duration
}

// NewStore creates a bounded ephemeral handover store.
func NewStore() *Store {
	return &Store{
		entries: make(map[string]*storedEntry),
		now:     time.Now,
		ttl:     EntryTTL,
	}
}

func (s *Store) clock() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

func (s *Store) entryTTL() time.Duration {
	if s.ttl > 0 {
		return s.ttl
	}
	return EntryTTL
}

// Put validates, normalizes, and stores a single-use handover clip.
func (s *Store) Put(ctx context.Context, input PutInput) (string, Clip, error) {
	scope := strings.TrimSpace(input.Scope)
	clientMessageID := strings.TrimSpace(input.ClientMessageID)
	purpose := NormalizePurpose(input.Purpose)
	if scope == "" || clientMessageID == "" || purpose == "" {
		return "", Clip{}, errors.New("scope, client_message_id, and purpose are required")
	}
	clip, err := PrepareClip(ctx, input.MediaType, input.Raw)
	if err != nil {
		return "", Clip{}, err
	}
	if int64(clip.size()) > MaxTotalBytes {
		return "", Clip{}, ErrTooLarge
	}
	id, err := newHandoverID()
	if err != nil {
		return "", Clip{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		s.entries = make(map[string]*storedEntry)
	}
	now := s.clock()
	s.sweepExpiredLocked(now)
	for len(s.entries) >= MaxEntries || s.totalBytes+int64(clip.size()) > MaxTotalBytes {
		if !s.evictOldestLocked() {
			break
		}
	}
	s.entries[id] = &storedEntry{
		id:              id,
		scope:           scope,
		clientMessageID: clientMessageID,
		purpose:         purpose,
		clip:            clip,
		expiresAt:       now.Add(s.entryTTL()),
		// Release unclaimed audio even if this is the last request on the server.
		cleanup: time.AfterFunc(s.entryTTL(), func() { s.Discard(id) }),
	}
	s.order = append(s.order, id)
	s.totalBytes += int64(clip.size())
	return id, clip, nil
}

// Take atomically consumes a stored clip only if it exists, has not expired,
// and matches the exact scope, client_message_id, and purpose. Mismatched
// lookups also delete the entry to prevent probing or cross-session reuse.
func (s *Store) Take(id, scope, clientMessageID, purpose string) (Clip, bool) {
	id = strings.TrimSpace(id)
	scope = strings.TrimSpace(scope)
	clientMessageID = strings.TrimSpace(clientMessageID)
	purpose = NormalizePurpose(purpose)
	if id == "" || scope == "" || clientMessageID == "" || purpose == "" {
		return Clip{}, false
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.entries == nil {
		return Clip{}, false
	}
	now := s.clock()
	s.sweepExpiredLocked(now)
	entry, ok := s.entries[id]
	if !ok {
		return Clip{}, false
	}
	s.deleteLocked(id)
	if now.After(entry.expiresAt) {
		return Clip{}, false
	}
	if entry.scope != scope || entry.clientMessageID != clientMessageID || entry.purpose != purpose {
		return Clip{}, false
	}
	return entry.clip, true
}

// Discard removes an unconsumed handover clip (for example when the executing
// model does not support native audio).
func (s *Store) Discard(id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteLocked(id)
}

// NormalizePurpose canonicalizes the handover purpose.
func NormalizePurpose(purpose string) string {
	switch strings.ToLower(strings.TrimSpace(purpose)) {
	case PurposeResponse:
		return PurposeResponse
	case PurposeSteer:
		return PurposeSteer
	default:
		return ""
	}
}

func (s *Store) sweepExpiredLocked(now time.Time) {
	kept := s.order[:0]
	for _, id := range s.order {
		entry, ok := s.entries[id]
		if !ok {
			continue
		}
		if now.After(entry.expiresAt) {
			s.deleteLocked(id)
			continue
		}
		kept = append(kept, id)
	}
	s.order = kept
}

func (s *Store) evictOldestLocked() bool {
	for len(s.order) > 0 {
		id := s.order[0]
		s.order = s.order[1:]
		if _, ok := s.entries[id]; ok {
			s.deleteLocked(id)
			return true
		}
	}
	return false
}

func (s *Store) deleteLocked(id string) {
	entry, ok := s.entries[id]
	if !ok {
		return
	}
	entry.cleanup.Stop()
	delete(s.entries, id)
	s.totalBytes -= int64(entry.clip.size())
}

func newHandoverID() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate handover id: %w", err)
	}
	return "vh_" + base64.RawURLEncoding.EncodeToString(buf), nil
}
