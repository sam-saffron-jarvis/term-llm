package serve

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/liveprogress"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// serveLiveDelegator runs delegated voice requests as ordinary chat turns. It
// holds no cached session ID: the call's binding can change, and every
// delegation must resolve it exactly once so one delegation stays atomic with
// respect to a concurrent switch.
type serveLiveDelegator struct {
	server *serveServer
	live   *liveSession
	// toolResendInterval and toolTimeout pace a round of page tool calls; zero
	// means the client-delegation defaults.
	toolResendInterval time.Duration
	toolTimeout        time.Duration
}

// Run executes one delegation in the bound session and streams its speakable
// output back to the voice model. The binding is snapshotted once so the whole
// delegation, including any steering it admits for itself, targets one session
// even if the call switches mid-turn. The turn that was already running stays
// owned by the session it started in; the switch takes effect on the next one.
func (d *serveLiveDelegator) Run(ctx context.Context, request live.DelegationRequest, emit func(live.DelegationChunk)) error {
	if strings.TrimSpace(request.Input) == "" {
		return errors.New("the voice delegation contained no request")
	}
	s := d.server
	if s == nil || s.sessionMgr == nil {
		return errors.New("the session runtime is unavailable")
	}
	sessionID := ""
	if d.live != nil {
		sessionID = d.live.boundSession()
	}
	if sessionID == "" {
		return errors.New("the live call is not bound to a chat session")
	}
	if run := s.ensureResponseRuns().activeRun(sessionID); run != nil {
		var cursor liveRunCursor
		admitted, err := d.steerRun(ctx, sessionID, request, run, &cursor)
		if err != nil {
			return err
		}
		if admitted {
			return d.followRun(ctx, run, emit, liveprogress.New(emit, time.Now), cursor)
		}
		return live.ErrDelegationBusy
	}
	ctx = linkedLiveContext(ctx, d.live)
	runtime, _, err := s.linkedRuntimeForRequest(ctx, sessionID)
	if err != nil {
		if errors.Is(err, errServeSessionBusy) {
			return live.ErrDelegationBusy
		}
		return err
	}
	message := core.ExpandedUserText(strings.TrimSpace(request.Input), live.DelegationPrompt(request.Input, request.TranscriptDelta))
	message = d.maybeAttachLiveHandover(ctx, runtime, sessionID, request.ID, runtime.defaultModel, message)
	// The page tools are read once, so every round of this delegation offers the
	// same ones; a declaration that changes meanwhile applies to the next.
	tools := d.pageTools()
	run, err := d.startDelegatedRun(runtime, sessionID, d.previousResponseID(ctx, runtime, sessionID), []core.Message{message}, tools)
	if err != nil {
		if errors.Is(err, errServeSessionBusy) {
			return live.ErrDelegationBusy
		}
		d.live.consumeDelegationAudio(request.ID)
		return err
	}
	d.live.consumeDelegationAudio(request.ID)
	return d.streamDelegation(ctx, sessionID, run, tools, emit)
}

// previousResponseID is the response a delegated run in sessionID continues.
func (d *serveLiveDelegator) previousResponseID(ctx context.Context, runtime *serveRuntime, sessionID string) string {
	if previous := strings.TrimSpace(runtime.getLastResponseID()); previous != "" {
		return previous
	}
	return d.server.latestDurableResponseIDForSession(ctx, sessionID)
}

// streamRunProgress lets the caller's tracker span every run of a delegation.
func (d *serveLiveDelegator) streamRunProgress(ctx context.Context, run *responseRun, emit func(live.DelegationChunk), progress *liveprogress.Progress) error {
	return d.followRun(ctx, run, emit, progress, liveRunCursor{})
}

// A call joining a pre-existing task must not read back the task's backlog,
// or unrelated text generated while its first question is still queued.
type liveRunCursor struct {
	after   int64
	pending string
}

func (d *serveLiveDelegator) followRun(ctx context.Context, run *responseRun, emit func(live.DelegationChunk), progress *liveprogress.Progress, cursor liveRunCursor) error {
	ticker := time.NewTicker(liveprogress.TickInterval)
	defer ticker.Stop()
	for {
		subscription := run.subscribe(cursor.after)
		if subscription.snapshotRequired {
			return errors.New("the response stream fell too far behind")
		}
		events := subscription.ch
		// A replayed backlog, and whatever reached the subscription meanwhile, is
		// folded before anything is announced, so a prompt answered within it is
		// never spoken as still pending.
		if done, err := d.applyRunBacklog(subscription.replay, events, &cursor, emit, progress); done {
			if events != nil {
				run.unsubscribe(events)
			}
			return err
		}
		progress.Tick()
		if events == nil {
			return liveRunStatusError(subscription.status)
		}
		closed := false
		for !closed {
			select {
			case <-ctx.Done():
				run.unsubscribe(events)
				return ctx.Err()
			case <-ticker.C:
				// The ticker can win the select over queued events; fold them
				// first so the tick sees the state they leave.
				if done, err := d.applyRunBacklog(nil, events, &cursor, emit, progress); done {
					run.unsubscribe(events)
					return err
				}
				progress.Tick()
			case event, open := <-events:
				if !open {
					closed = true
					continue
				}
				done, err := d.applyRunBacklog([]responseRunEvent{event}, events, &cursor, emit, progress)
				if done {
					run.unsubscribe(events)
					return err
				}
				progress.Tick()
				if d.live != nil {
					d.live.touch()
				}
			}
		}
		run.unsubscribe(events)
	}
}

// liveRunDrainLimit bounds how many already-queued events one batch folds, so
// a stream that never pauses still lets progress tick.
const liveRunDrainLimit = 256

// applyRunBacklog applies events already in hand, then every event the
// subscription already holds, so progress is ticked on the state the batch
// leaves: a prompt and its answer that arrive together are never announced. It
// never waits for an event; a nil or closed channel ends the batch, and the
// caller's next receive sees the close.
func (d *serveLiveDelegator) applyRunBacklog(backlog []responseRunEvent, events <-chan responseRunEvent, cursor *liveRunCursor, emit func(live.DelegationChunk), progress *liveprogress.Progress) (bool, error) {
	for _, event := range backlog {
		if done, err := cursor.applyRunEvent(event, emit, progress); done {
			return true, err
		}
	}
	for range liveRunDrainLimit {
		select {
		case event, open := <-events:
			if !open {
				return false, nil
			}
			if done, err := cursor.applyRunEvent(event, emit, progress); done {
				return true, err
			}
		default:
			return false, nil
		}
	}
	return false, nil
}

// applyRunEvent maps one run event to voice output and reports whether the run
// reached a terminal state. Progress state is updated but not ticked; the
// caller decides when notes are due.
func (cursor *liveRunCursor) applyRunEvent(event responseRunEvent, emit func(live.DelegationChunk), progress *liveprogress.Progress) (bool, error) {
	cursor.after = event.Sequence
	if cursor.pending != "" {
		switch event.Event {
		case "response.steering":
			var message struct {
				ID string `json:"client_message_id"`
			}
			if json.Unmarshal(event.Data, &message) == nil && message.ID == cursor.pending {
				cursor.pending = ""
			}
			return false, nil
		case "response.completed":
			return true, errors.New("the task finished before it received the voice request")
		case "response.failed", "response.cancelled":
		default:
			return false, nil
		}
	}
	switch event.Event {
	case "response.output_text.delta":
		var payload struct {
			Delta string `json:"delta"`
		}
		if err := json.Unmarshal(event.Data, &payload); err == nil && payload.Delta != "" {
			emit(live.DelegationChunk{Channel: live.ChannelSpeakable, Text: payload.Delta})
		}
	case "response.completed":
		return true, nil
	case "response.cancelled":
		return true, errors.New("the request was cancelled")
	case "response.failed":
		return true, liveRunFailure(event.Data)
	}
	progress.Observe(event.Event, event.Data)
	return false, nil
}

func liveRunFailure(data []byte) error {
	var payload struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(data, &payload); err == nil {
		if message := strings.TrimSpace(payload.Error.Message); message != "" {
			return errors.New(message)
		}
		if message := strings.TrimSpace(payload.Message); message != "" {
			return errors.New(message)
		}
	}
	return errors.New("the request failed")
}

func liveRunStatusError(status string) error {
	switch status {
	case "completed", "":
		return nil
	case "cancelled":
		return errors.New("the request was cancelled")
	default:
		return errors.New("the request failed")
	}
}
