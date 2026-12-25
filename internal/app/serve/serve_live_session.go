package serve

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/voicehandover"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
)

type liveSessionEvent struct {
	Sequence int            `json:"sequence"`
	Type     string         `json:"type"`
	Data     map[string]any `json:"data,omitempty"`
	At       time.Time      `json:"at"`
}

// liveSession binds one provider voice call to one chat session and fans its
// events out to the browser tabs watching it. The binding is mutable: the call
// can switch which chat session it drives, so sessionID is guarded by mu.
type liveSession struct {
	id          string
	linkedOwner *linkeddevices.LiveOwner

	mu                sync.Mutex
	sessionID         string
	controller        *live.Controller
	providerSession   live.Session
	voiceSession      live.VoiceSession
	pcmSession        live.PCMSession
	capabilities      live.Capabilities
	cancel            context.CancelFunc
	lastActivity      time.Time
	ended             bool
	audioTokenHash    [sha256.Size]byte
	audioTokenExpires time.Time
	audioTokenSet     bool
	audioAttached     bool
	audioActive       bool
	// delegationMode and delegationContext are fixed for the call: set from the
	// start request before registerLiveSession publishes the record, read-only
	// afterwards, so they need no lock.
	delegationMode    string
	delegationContext string
	// clientDelegations retains bounded rounds for replay and shutdown.
	clientDelegations []*liveClientDelegation
	// clientTools and clientToolRequests retain page offers and published rounds.
	clientTools          []json.RawMessage
	clientToolRequests   []*liveClientToolRequest
	clientToolLeases     core.ClientToolLeaseRegistry
	clientToolGeneration uint64
	audioHandover        voicehandover.LiveTracker
	events               []liveSessionEvent
	eventHead            int
	nextSequence         int
	subscribers          map[int]chan liveSessionEvent
	subscriberDropped    map[int]bool
	nextSubscriber       int
	diagnosticLast       time.Time
	diagnosticReports    int
}

func newLiveSession(id, sessionID string) *liveSession {
	return &liveSession{
		id:                id,
		sessionID:         sessionID,
		lastActivity:      time.Now(),
		subscribers:       make(map[int]chan liveSessionEvent),
		subscriberDropped: make(map[int]bool),
	}
}

// boundSession reports the chat session the call is bound to right now.
func (l *liveSession) boundSession() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sessionID
}

// providerSessionRef returns the provider session for host-initiated writes.
// Callers must not hold l.mu while using it.
func (l *liveSession) providerSessionRef() live.Session {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.providerSession
}

func (l *liveSession) appendEvent(eventType string, data map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appendEventLocked(eventType, data)
}

// appendBindingEvent publishes an event that names the call's bound chat session.
// The binding is read under the same lock that publishes the event: a rebind
// completes and publishes live.session_changed inside that critical section, so
// reading the binding with a separate acquisition would let a delegation event
// carry the session the call has just left and drag a watching browser back to it.
func (l *liveSession) appendBindingEvent(eventType string, data map[string]any) {
	if data == nil {
		data = map[string]any{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	data["session_id"] = l.sessionID
	l.appendEventLocked(eventType, data)
}

// appendEventLocked publishes eventType while l.mu is already held. Callers that
// must publish inside a wider critical section (the rebind path, so two racing
// rebinds cannot publish out of order) use it to avoid re-locking.
func (l *liveSession) appendEventLocked(eventType string, data map[string]any) {
	if l.ended {
		// The stream is terminal: a browser that reconnects must not see events
		// published after the call ended.
		return
	}
	l.lastActivity = time.Now()
	l.nextSequence++
	event := liveSessionEvent{Sequence: l.nextSequence, Type: eventType, Data: data, At: time.Now().UTC()}
	if len(l.events) < liveEventHistoryLimit {
		l.events = append(l.events, event)
	} else {
		l.events[l.eventHead] = event
		l.eventHead = (l.eventHead + 1) % len(l.events)
	}
	if eventType == liveEventEnded {
		l.ended = true
		// A terminal stream also ends device waiters and foreground leases.
		l.abandonClientWaitersLocked()
	}
	for id, subscriber := range l.subscribers {
		select {
		case subscriber <- event:
		default:
			// Make the SSE handler reconnect and replay from its last
			// acknowledged sequence rather than silently losing events.
			l.subscriberDropped[id] = true
			l.revokeClientToolLeasesLocked("live event owner overflowed", id)
			close(subscriber)
			delete(l.subscribers, id)
		}
	}
}

func (l *liveSession) eventRangesLocked() ([]liveSessionEvent, []liveSessionEvent) {
	if l.eventHead == 0 {
		return l.events, nil
	}
	return l.events[l.eventHead:], l.events[:l.eventHead]
}

func (l *liveSession) subscribe(after int) ([]liveSessionEvent, int, <-chan liveSessionEvent, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	var replay []liveSessionEvent
	first, second := l.eventRangesLocked()
	for _, events := range [][]liveSessionEvent{first, second} {
		for _, event := range events {
			if event.Sequence > after {
				replay = append(replay, event)
			}
		}
	}
	if l.ended {
		return replay, 0, nil, true
	}
	id := l.nextSubscriber
	l.nextSubscriber++
	ch := make(chan liveSessionEvent, liveSubscriberBuffer)
	if len(l.subscribers) > 0 {
		l.revokeClientToolLeasesLocked("live event owner became ambiguous", -1)
	}
	l.subscribers[id] = ch
	return replay, id, ch, false
}

func (l *liveSession) unsubscribe(id int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revokeClientToolLeasesLocked("live event owner disconnected", id)
	if ch, ok := l.subscribers[id]; ok {
		delete(l.subscribers, id)
		close(ch)
	}
	delete(l.subscriberDropped, id)
}

// running returns the controller, or nil while the call is still starting.
func (l *liveSession) running() (*live.Controller, context.CancelFunc) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.controller, l.cancel
}

// subscriberOverflowed reports whether a browser fell behind and had its
// stream closed, so the reconnect with ?after= is explained in the log.
func (l *liveSession) subscriberOverflowed(id int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.subscriberDropped[id] {
		return false
	}
	delete(l.subscriberDropped, id)
	return true
}

func (l *liveSession) touch() {
	l.mu.Lock()
	l.lastActivity = time.Now()
	l.mu.Unlock()
}

func (l *liveSession) acceptDiagnostic(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || l.diagnosticReports >= liveDiagnosticsMaxCount {
		return false
	}
	if !l.diagnosticLast.IsZero() && now.Sub(l.diagnosticLast) < liveDiagnosticsMinGap {
		return false
	}
	l.diagnosticLast = now
	l.diagnosticReports++
	return true
}

func (l *liveSession) idleFor(now time.Time) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	return now.Sub(l.lastActivity)
}

func (l *liveSession) issueAudioToken(now time.Time, lifetime time.Duration) (string, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return "", fmt.Errorf("generate audio capability: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(secret)
	l.mu.Lock()
	l.audioTokenHash = sha256.Sum256([]byte(token))
	l.audioTokenExpires = now.Add(lifetime)
	l.audioTokenSet = true
	l.mu.Unlock()
	return token, nil
}

func (l *liveSession) claimAudio(token string, now time.Time) (live.PCMSession, bool) {
	hash := sha256.Sum256([]byte(token))
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || l.pcmSession == nil || !l.audioTokenSet || l.audioAttached || now.After(l.audioTokenExpires) {
		return nil, false
	}
	if subtle.ConstantTimeCompare(hash[:], l.audioTokenHash[:]) != 1 {
		return nil, false
	}
	l.audioTokenSet = false
	l.audioAttached = true
	l.audioActive = true
	l.lastActivity = now
	return l.pcmSession, true
}

func (l *liveSession) attachedAudio() (live.PCMSession, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || !l.audioActive || l.pcmSession == nil {
		return nil, false
	}
	return l.pcmSession, true
}

func (l *liveSession) releaseAudio() {
	l.mu.Lock()
	l.audioActive = false
	l.mu.Unlock()
}

func (l *liveSession) audioWasAttached() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.audioAttached
}

func (l *liveSession) closeSubscribers() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = true
	l.audioActive = false
	for id, ch := range l.subscribers {
		delete(l.subscribers, id)
		close(ch)
	}
	// Teardown may precede live.ended; retain entries to refuse late results.
	l.abandonClientWaitersLocked()
}

// abandonClientWaitersLocked releases every host waiter blocked on the client —
// delegations and page tool calls alike — because the call has ended.
func (l *liveSession) abandonClientWaitersLocked() {
	l.revokeClientToolLeasesLocked("live call ended", -1)
	for _, entry := range l.clientDelegations {
		entry.abandonLocked()
	}
	for _, entry := range l.clientToolRequests {
		entry.abandonLocked()
	}
	l.audioHandover.Abandon("", true)
}
