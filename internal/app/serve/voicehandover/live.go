package voicehandover

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	LiveEventRequested  = "live.audio_handover_requested"
	LiveDefaultTimeout  = 1500 * time.Millisecond
	LiveHistoryLimit    = 32
	LiveRequestIDHeader = "X-Term-LLM-Handover-Request-ID"
	LiveSessionIDHeader = "X-Term-LLM-Handover-Session-ID"
)

type liveEntry struct {
	delegationID string
	requestID    string
	sessionID    string
	deadline     time.Time
	done         chan struct{}
	settled      bool
	abandoned    bool
	consumed     bool
	clip         Clip
	hasClip      bool
}

func (e *liveEntry) abandonLocked() {
	if e.done == nil {
		return
	}
	e.abandoned = true
	e.settled = true
	close(e.done)
	e.done = nil
}

// LiveTracker owns ephemeral delegation audio handover state for one live call.
type LiveTracker struct {
	mu                sync.Mutex
	enabled           bool
	ended             bool
	typedInputPending bool
	timeout           time.Duration
	entries           []*liveEntry
}

// SetEnabled records whether the live client negotiated audio_handover support.
func (t *LiveTracker) SetEnabled(enabled bool) {
	t.mu.Lock()
	t.enabled = enabled
	t.mu.Unlock()
}

// Enabled reports whether the live client negotiated audio_handover support.
func (t *LiveTracker) Enabled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.enabled
}

// SetTimeout overrides the wait timeout (zero uses LiveDefaultTimeout).
func (t *LiveTracker) SetTimeout(d time.Duration) {
	t.mu.Lock()
	t.timeout = d
	t.mu.Unlock()
}

// MarkTypedInput suppresses handover on the next delegation caused by typed /text input.
func (t *LiveTracker) MarkTypedInput() {
	t.mu.Lock()
	t.typedInputPending = true
	t.mu.Unlock()
}

// ClearTypedInput clears typed-input suppression when spoken user audio arrives.
func (t *LiveTracker) ClearTypedInput() {
	t.mu.Lock()
	t.typedInputPending = false
	t.mu.Unlock()
}

// HasEntry reports whether delegationID has been tracked (used by tests).
func (t *LiveTracker) HasEntry(delegationID string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.lookupLocked(delegationID) != nil
}

// Abandon abandons pending handovers for sessionID (or all if sessionID == "").
func (t *LiveTracker) Abandon(sessionID string, endCall bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if endCall {
		t.ended = true
	}
	for _, entry := range t.entries {
		if sessionID != "" && entry.sessionID != sessionID {
			continue
		}
		entry.abandonLocked()
		entry.clip = Clip{}
		entry.hasClip = false
	}
}

// Consume releases the ephemeral WAV held for delegationID once attached.
func (t *LiveTracker) Consume(delegationID string) {
	delegationID = strings.TrimSpace(delegationID)
	if delegationID == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.lookupLocked(delegationID)
	if entry == nil {
		return
	}
	entry.consumed = true
	entry.clip = Clip{}
	entry.hasClip = false
}

// Request asks the live client for the pinned mic clip for delegationID (if
// negotiated and not suppressed by typed input) via publishEvent and waits up
// to the bounded timeout. Duplicate calls for the same delegationID reuse the
// pending or settled entry until Consume clears it.
func (t *LiveTracker) Request(
	ctx context.Context,
	sessionID, delegationID string,
	publishEvent func(payload map[string]any) bool,
) (Clip, bool) {
	sessionID = strings.TrimSpace(sessionID)
	delegationID = strings.TrimSpace(delegationID)
	if sessionID == "" || delegationID == "" {
		return Clip{}, false
	}

	t.mu.Lock()
	if t.ended || !t.enabled {
		t.mu.Unlock()
		return Clip{}, false
	}
	if entry := t.lookupLocked(delegationID); entry != nil {
		if entry.sessionID != sessionID || entry.consumed {
			t.mu.Unlock()
			return Clip{}, false
		}
		if entry.settled {
			clip, ok := entry.clip, entry.hasClip
			t.mu.Unlock()
			return clip, ok
		}
		wait, deadline := entry.done, entry.deadline
		t.mu.Unlock()
		return t.waitEntry(ctx, entry, wait, deadline)
	}
	if t.typedInputPending {
		t.typedInputPending = false
		t.recordLocked(&liveEntry{delegationID: delegationID, sessionID: sessionID, settled: true})
		t.mu.Unlock()
		return Clip{}, false
	}
	reqID, err := newLiveRequestID()
	if err != nil {
		t.mu.Unlock()
		return Clip{}, false
	}
	timeout := t.timeout
	if timeout <= 0 {
		timeout = LiveDefaultTimeout
	}
	deadline := time.Now().Add(timeout)
	wait := make(chan struct{})
	entry := &liveEntry{
		delegationID: delegationID,
		requestID:    reqID,
		sessionID:    sessionID,
		deadline:     deadline,
		done:         wait,
	}
	t.recordLocked(entry)
	t.mu.Unlock()

	if publishEvent != nil && !publishEvent(map[string]any{
		"delegation_id": delegationID,
		"request_id":    reqID,
		"session_id":    sessionID,
		"deadline_ms":   deadline.UnixMilli(),
	}) {
		t.expireEntry(entry)
		return Clip{}, false
	}
	return t.waitEntry(ctx, entry, wait, deadline)
}

// Complete settles a pending delegation audio handover request.
func (t *LiveTracker) Complete(delegationID, requestID, sessionID string, clip *Clip) (status int, duplicate bool, msg string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return http.StatusGone, false, "live session has ended"
	}
	entry := t.lookupLocked(delegationID)
	if entry == nil {
		return http.StatusNotFound, false, "live delegation audio request not found"
	}
	if subtle.ConstantTimeCompare([]byte(entry.requestID), []byte(requestID)) != 1 {
		return http.StatusConflict, false, "live delegation audio request id mismatch"
	}
	if entry.sessionID != sessionID {
		return http.StatusConflict, false, "live delegation session mismatch"
	}
	if entry.settled {
		if entry.abandoned {
			return http.StatusGone, false, "live delegation audio request expired"
		}
		return http.StatusOK, true, ""
	}
	if time.Now().After(entry.deadline) {
		entry.abandonLocked()
		return http.StatusGone, false, "live delegation audio request expired"
	}
	if clip != nil && len(clip.WAV) > 0 {
		entry.clip = *clip
		entry.hasClip = true
	}
	entry.settled = true
	if entry.done != nil {
		close(entry.done)
		entry.done = nil
	}
	return http.StatusOK, false, ""
}

// HandleLiveUpload serves POST /v1/live/sessions/{liveID}/delegations/{delegationID}/audio.
func (t *LiveTracker) HandleLiveUpload(w http.ResponseWriter, r *http.Request, delegationID string, touch func(), writeErr ErrorWriter) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeErr(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	requestID := strings.TrimSpace(r.Header.Get(LiveRequestIDHeader))
	sessionID := strings.TrimSpace(r.Header.Get(LiveSessionIDHeader))
	if delegationID == "" || requestID == "" || sessionID == "" {
		writeErr(w, http.StatusBadRequest, "invalid_request_error", "delegation id, request id, and session id are required")
		return
	}

	clip, ok := parseLiveHandoverPayload(w, r, writeErr)
	if !ok {
		return
	}
	status, duplicate, errMsg := t.Complete(delegationID, requestID, sessionID, clip)
	if status != http.StatusOK {
		errType := "invalid_request_error"
		if status == http.StatusConflict {
			errType = "conflict_error"
		}
		writeErr(w, status, errType, errMsg)
		return
	}
	if touch != nil {
		touch()
	}
	resp := map[string]any{"ok": true, "attached": clip != nil}
	if duplicate {
		resp["duplicate"] = true
	}
	writeHandoverJSON(w, http.StatusOK, resp)
}

func parseLiveHandoverPayload(w http.ResponseWriter, r *http.Request, writeErr ErrorWriter) (*Clip, bool) {
	contentType := strings.TrimSpace(r.Header.Get("Content-Type"))
	if strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		var body struct {
			Available bool `json:"available"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "invalid audio handover notice")
			return nil, false
		}
		if body.Available {
			writeErr(w, http.StatusBadRequest, "invalid_request_error", "audio payload is required when available is true")
			return nil, false
		}
		return nil, true
	}
	if core.AudioMediaType(contentType) == "" {
		writeErr(w, http.StatusUnsupportedMediaType, "invalid_request_error", "unsupported audio handover content type")
		return nil, false
	}
	raw, status, errMsg := readBoundedUpload(w, r)
	if status != 0 {
		writeErr(w, status, "invalid_request_error", errMsg)
		return nil, false
	}
	prepared, err := PrepareClip(r.Context(), contentType, raw)
	if err != nil {
		if errors.Is(err, ErrSilentAudio) {
			return nil, true
		}
		if errors.Is(err, ErrTooLarge) {
			writeErr(w, http.StatusRequestEntityTooLarge, "invalid_request_error", err.Error())
			return nil, false
		}
		writeErr(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return nil, false
	}
	return &prepared, true
}

func (t *LiveTracker) lookupLocked(delegationID string) *liveEntry {
	for i := len(t.entries) - 1; i >= 0; i-- {
		if t.entries[i].delegationID == delegationID {
			return t.entries[i]
		}
	}
	return nil
}

func (t *LiveTracker) recordLocked(entry *liveEntry) {
	t.entries = append(t.entries, entry)
	if len(t.entries) > LiveHistoryLimit {
		evict := t.entries[0]
		evict.abandonLocked()
		evict.clip = Clip{}
		evict.hasClip = false
		t.entries = t.entries[1:]
	}
}

func (t *LiveTracker) waitEntry(ctx context.Context, entry *liveEntry, wait <-chan struct{}, deadline time.Time) (Clip, bool) {
	remaining := time.Until(deadline)
	if remaining <= 0 {
		t.expireEntry(entry)
		return Clip{}, false
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()

	select {
	case <-wait:
	case <-timer.C:
		t.expireEntry(entry)
		return Clip{}, false
	case <-ctx.Done():
		t.expireEntry(entry)
		return Clip{}, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended || entry.abandoned || entry.consumed || !entry.hasClip {
		return Clip{}, false
	}
	return entry.clip, true
}

func (t *LiveTracker) expireEntry(entry *liveEntry) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !entry.settled {
		entry.abandonLocked()
	}
	entry.clip = Clip{}
	entry.hasClip = false
}

func newLiveRequestID() (string, error) {
	buf := make([]byte, 18)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return "ahr_" + base64.RawURLEncoding.EncodeToString(buf), nil
}
