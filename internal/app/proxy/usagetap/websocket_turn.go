package usagetap

import (
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/requestmeta"
)

// MaxWebSocketTurns bounds the total callbacks from one WebSocket, including
// turns emitted by Finish. Once full, the observer ignores new response IDs
// without evicting previously seen IDs or abandoning already observed starts.
// A connection lasts up to an hour, so this allows a response every second.
const MaxWebSocketTurns = 4096

// WebSocketTurn is one immutable, server-observed Responses turn. It never
// exposes the response ID. Outcome is "complete", "incomplete", or "unknown".
// Started and Ended are local observation times. Started is zero if no start
// was observed. Usage contains only the first terminal snapshot's
// evidence (or unknown counts if no terminal was observed), with Turns set to 1.
// RequestMeta and RequestedAt are present only for an unambiguously matched
// client response.create. They never replace response usage or identity.
type WebSocketTurn struct {
	ResponseMeta   *ResponseMetadata
	RequestMeta    *requestmeta.Metadata
	RequestedAt    time.Time
	Started, Ended time.Time
	Usage          Usage
	Outcome        string
}

// SetTurnObserver opts into per-turn callbacks for a Responses WebSocket.
// Set it before the first Feed (nil disables it); later calls have no effect.
// The observer runs synchronously in Feed or Finish and must not call back into
// the tap. The first terminal event for a nonempty response ID of at most 256
// bytes emits once; subsequent snapshots cannot change the emitted turn. This
// does not affect the aggregate, which can still accept later snapshots.
func (w *WebSocket) SetTurnObserver(observe func(WebSocketTurn)) {
	if w.started || w.parser.finished || w.parser.protocol != Responses {
		return
	}
	w.turns, w.client = nil, nil
	if observe != nil {
		w.turns = &webSocketTurns{observe: observe, starts: make(map[string]webSocketStart), activity: w.activity}
		w.activity.known.Store(true)
	}
}

type webSocketStart struct {
	at          time.Time // A zero time is a tombstone, not an open turn.
	requestMeta *requestmeta.Metadata
	requestedAt time.Time
}

type webSocketTurns struct {
	observe      func(WebSocketTurn)
	starts       map[string]webSocketStart
	activity     *webSocketActivity
	afterGap     bool
	pendingMeta  *requestmeta.Metadata
	pendingAt    time.Time
	lostRequests bool
}

func (t *webSocketTurns) lookup(id string) (start webSocketStart, eligible bool) {
	if id == "" || len(id) > maxResponseIDBytes {
		return webSocketStart{}, false
	}
	start, seen := t.starts[id]
	if seen {
		return start, !start.at.IsZero()
	}
	return webSocketStart{}, len(t.starts) < MaxWebSocketTurns
}

func (t *webSocketTurns) start(id string, created bool) {
	start, eligible := t.lookup(id)
	if !eligible || !start.at.IsZero() {
		if created && !t.pendingAt.IsZero() {
			t.loseRequests() // Cannot bind this create to a fresh response ID.
		}
		return
	}
	if t.afterGap && !created {
		// This ID may have started or even finished in the skipped message.
		t.starts[id] = webSocketStart{}
		return
	}
	if !created && !t.pendingAt.IsZero() {
		// A progress-first response does not attest which create was accepted.
		t.loseRequests()
	}
	start.at = time.Now()
	if created {
		if t.pendingMeta != nil {
			start.requestMeta, start.requestedAt = t.pendingMeta, t.pendingAt
		}
		t.pendingMeta, t.pendingAt = nil, time.Time{}
	}
	t.starts[id] = start
}

func (t *webSocketTurns) end(id, outcome string, u Usage, bad bool, metadata *ResponseMetadata) {
	started, eligible := t.lookup(id)
	if !eligible {
		return
	}
	t.starts[id] = webSocketStart{}
	if started.at.IsZero() && !t.pendingAt.IsZero() {
		t.loseRequests() // A terminal without a creation cannot bind the request.
	}
	if t.afterGap && started.at.IsZero() {
		return // A terminal alone is no longer reliable first-terminal evidence.
	}
	ended := time.Now()
	if u.Ambiguous {
		u.Model, u.Tier = "", ""
	}
	if !bad && hasCounts(u) {
		u.Source = Partial
		if outcome == "complete" {
			u.Source = Reported
		}
	}
	u.Turns = 1
	t.observe(WebSocketTurn{Started: started.at, Ended: ended, Usage: u, Outcome: outcome, ResponseMeta: metadata, RequestMeta: started.requestMeta, RequestedAt: started.requestedAt})
}

func (t *webSocketTurns) request(data []byte) {
	meta, skipped, valid := requestmeta.WebSocketCreate(data)
	if !valid {
		t.loseRequests()
	}
	if meta != nil || skipped || !valid { // The server may accept what we can't read.
		t.noteRequest(meta)
	}
}

// A skipped client message occupies the next create slot, but provides no
// evidence for it. A server creation consumes that slot and restores matching.
func (t *webSocketTurns) noteRequest(meta *requestmeta.Metadata) {
	t.activity.request()
	if t.lostRequests || !t.pendingAt.IsZero() {
		// Without an echoed ID, overlapping creates cannot safely be paired.
		t.loseRequests()
		return
	}
	t.pendingMeta, t.pendingAt = meta, time.Now()
}

func (t *webSocketTurns) loseRequests() {
	t.pendingMeta, t.pendingAt = nil, time.Time{}
	t.lostRequests = true
}

// A skipped message could have ended any pending turn. Finalize each as
// incomplete once; only a fresh, explicit creation can establish a new turn.
func (t *webSocketTurns) gap() bool {
	t.afterGap = true
	t.loseRequests()
	return t.finish()
}

func (t *webSocketTurns) finish() bool {
	emitted := false
	ended := time.Now()
	u := emptyUsage()
	u.Turns = 1
	for id, started := range t.starts {
		if !started.at.IsZero() {
			emitted = true
			t.starts[id] = webSocketStart{}
			t.observe(WebSocketTurn{Started: started.at, Ended: ended, Usage: u, Outcome: "incomplete", RequestMeta: started.requestMeta, RequestedAt: started.requestedAt})
		}
	}
	return emitted
}

func webSocketTurnOutcome(typ, status string) string {
	if typ == "response.failed" || typ == "response.incomplete" {
		return "incomplete"
	}
	switch status {
	case "failed", "incomplete", "cancelled", "canceled":
		return "incomplete"
	case "completed":
		return "complete"
	case "":
		if typ == "response.completed" {
			return "complete"
		}
	}
	return "unknown"
}
