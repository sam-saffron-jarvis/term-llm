package serve

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// serveLiveComponent owns call reservations, the shared provider, and Live's
// shutdown gate. Its zero value is ready for use by root host fixtures. The root
// adapter supplies config and the shutdown channel explicitly to lifecycle work.
// Lock order remains liveMu then liveSession.mu.
type serveLiveComponent struct {
	// liveControlProviderFactory is the test seam for the session assistant's
	// provider; nil resolves it through the shared fast-provider conventions.
	liveControlProviderFactory func(providerKey string) (core.Provider, error)
	liveClassifier             livecontrol.Classifier
	liveDecisionStore          *liveclassify.DecisionStore

	liveMu               sync.Mutex
	liveSessions         map[string]*liveSession
	liveByChat           map[string]string
	liveClosed           bool
	liveProviderInstance live.Provider
	liveProviderFactory  func(config.LiveConfig) (live.Provider, error) // test seam; nil → live.NewProvider
}

// provider returns the shared provider, building it on first use. One
// instance per server keeps provider-side session accounting (and the Codex
// child processes it owns) in a single place that shutdown can close.
func (s *serveLiveComponent) provider(liveConfig func() config.LiveConfig) (live.Provider, error) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveProviderInstance != nil {
		return s.liveProviderInstance, nil
	}
	cfg := liveConfig()
	build := live.NewProvider
	if s.liveProviderFactory != nil {
		build = s.liveProviderFactory
	}
	provider, err := build(cfg)
	if err != nil {
		return nil, err
	}
	s.liveProviderInstance = provider
	return provider, nil
}

// registerLiveSession reserves record's chat session, ending any call on it.
func (s *serveLiveComponent) registerLiveSession(record *liveSession) error {
	var displaced *liveSession
	defer func() { displaced.endDisplaced() }() // after unlocking
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed {
		return errors.New("server is shutting down")
	}
	if s.liveSessions == nil {
		s.liveSessions = make(map[string]*liveSession)
		s.liveByChat = make(map[string]string)
	}
	bound := record.boundSession()
	displaced = s.dropLiveSessionLocked(s.liveByChat[bound])
	s.liveSessions[record.id] = record
	s.liveByChat[bound] = record.id
	return nil
}

// endDisplaced ends a call, with no live lock held, that lost its chat session to
// a newer request: the user wins, and the old app may have died mid-call.
func (record *liveSession) endDisplaced() {
	if record != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		record.end(ctx)
	}
}

func (s *serveLiveComponent) lookupLiveSession(liveID string) (*liveSession, bool) {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	record, ok := s.liveSessions[liveID]
	return record, ok
}

func (s *serveLiveComponent) removeLiveSession(liveID string) *liveSession {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	return s.dropLiveSessionLocked(liveID)
}

func (s *serveLiveComponent) dropLiveSessionLocked(liveID string) *liveSession {
	record, ok := s.liveSessions[liveID]
	if !ok {
		return nil
	}
	delete(s.liveSessions, liveID)
	record.linkedOwner.Finish()
	// The binding is read while liveMu is held, so a concurrent rebind either
	// happened before this teardown (and is removed here) or refuses because the
	// call is already gone from liveSessions.
	if bound := record.boundSession(); s.liveByChat[bound] == liveID {
		delete(s.liveByChat, bound)
	}
	return record
}

// rebindLiveSession points a live call at another chat session and publishes
// live.session_changed, ending any call already on it. The caller must have
// resolved and validated target with no live locks held. It reports the previous
// binding so callers can tell a real move from a no-op, which emits no event.
func (s *serveLiveComponent) rebindLiveSession(record *liveSession, target liveSwitchTarget) (string, error) {
	if record == nil || strings.TrimSpace(target.SessionID) == "" {
		return "", fmt.Errorf("%w: a session number or id is required", errLiveSwitchInvalidTarget)
	}
	targetID := strings.TrimSpace(target.SessionID)
	var displaced *liveSession
	defer func() { displaced.endDisplaced() }() // after unlocking
	// Lock order is liveMu then record.mu, matching startLiveController.
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed || s.liveSessions[record.id] != record {
		return "", errLiveCallEnded
	}
	record.mu.Lock()
	defer record.mu.Unlock()
	if record.ended {
		// The event stream is terminal, so a later binding change would be
		// invisible to every browser. Refuse instead of moving silently.
		return "", errLiveCallEnded
	}
	previous := record.sessionID
	if targetID == previous {
		return previous, nil
	}
	displaced = s.dropLiveSessionLocked(s.liveByChat[targetID])
	delete(s.liveByChat, previous)
	s.liveByChat[targetID] = record.id
	record.revokeClientToolLeasesLocked("live session owner changed", -1)
	record.vision.Disable()
	record.audioHandover.Abandon(previous, false)
	record.sessionID = targetID
	record.lastActivity = time.Now()
	// Publish inside the same critical section so two racing rebinds cannot emit
	// out of order, and with the locked variant: appendEvent takes record.mu.
	record.appendEventLocked(liveEventSessionChanged, map[string]any{
		"session_id": targetID, "session_number": target.Number, "title": target.Title,
	})
	return previous, nil
}

// stopLiveSession ends a live call. It is safe to call for unknown ids so
// DELETE stays idempotent.
func (s *serveLiveComponent) stopLiveSession(ctx context.Context, liveID, reason string) {
	record := s.removeLiveSession(liveID)
	if record == nil {
		return
	}
	if reason == "idle" {
		record.appendEvent(liveEventError, map[string]any{"message": "The live session timed out."})
	}
	record.end(ctx)
}

// end tears down a call already removed from the component's indexes.
func (record *liveSession) end(ctx context.Context) {
	controller, cancel := record.running()
	if controller != nil {
		if err := controller.Close(ctx); err != nil {
			log.Printf("[live] close session %s: %v", record.id, err)
		}
	}
	if cancel != nil {
		cancel()
	}
	record.appendEvent(liveEventEnded, map[string]any{})
	record.closeSubscribers()
}

// watchLiveAudioAttachment prevents an authenticated but abandoned Gemini
// startup from retaining a provider connection indefinitely.
func (s *serveLiveComponent) watchLiveAudioAttachment(record *liveSession, shutdown <-chan struct{}) {
	timer := time.NewTimer(liveAudioAttachTimeout)
	defer timer.Stop()
	select {
	case <-timer.C:
		if _, ok := s.lookupLiveSession(record.id); !ok || record.audioWasAttached() {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		s.stopLiveSession(ctx, record.id, "audio-attach-timeout")
		cancel()
	case <-shutdown:
	}
}

// watchLiveIdle closes a live call that has seen no traffic for the configured
// idle timeout, so an abandoned browser tab cannot hold the provider session
// (and the chat session's voice binding) open forever.
func (s *serveLiveComponent) watchLiveIdle(record *liveSession, timeout time.Duration, shutdown <-chan struct{}) {
	ticker := time.NewTicker(liveIdleCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-shutdown:
			return
		case <-ticker.C:
			if _, ok := s.lookupLiveSession(record.id); !ok {
				return
			}
			if record.idleFor(time.Now()) < timeout {
				continue
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			s.stopLiveSession(ctx, record.id, "idle")
			cancel()
			return
		}
	}
}

// closeLiveSessions ends every live call. It runs before the session manager
// and store shut down so delegated turns cannot outlive their storage.
func (s *serveLiveComponent) closeLiveSessions(ctx context.Context) {
	s.liveMu.Lock()
	if s.liveClosed {
		s.liveMu.Unlock()
		return
	}
	s.liveClosed = true
	ids := make([]string, 0, len(s.liveSessions))
	for id := range s.liveSessions {
		ids = append(ids, id)
	}
	s.liveProviderInstance = nil
	s.liveMu.Unlock()
	for _, id := range ids {
		s.stopLiveSession(ctx, id, "shutdown")
	}
}
