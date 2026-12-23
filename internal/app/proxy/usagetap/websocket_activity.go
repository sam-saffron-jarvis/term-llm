package usagetap

import (
	"sync/atomic"
	"time"
)

// webSocketActivity is the only part of a tap that other goroutines may read.
// It follows responses apart from webSocketTurns, which stops matching them to
// requests as soon as that would take a guess.
type webSocketActivity struct {
	opened     time.Time
	message    atomic.Int64 // when the latest one ended, in nanoseconds since opened
	responding atomic.Bool
	known      atomic.Bool

	// Only for the tap itself. Providers run the requests in a lane (stream_id)
	// one after another, so the next response there also marks the end of one
	// whose own end couldn't be read. Without lanes, everything is in "".
	requested int             // requests without a reply
	lanes     map[string]bool // lanes with a response, and whether steering starts another
	ended     string          // ID of the response that ended last
}

func newWebSocketActivity() *webSocketActivity {
	return &webSocketActivity{opened: time.Now(), lanes: make(map[string]bool)}
}

// Activity returns when a message last passed in either direction, and whether
// a response is running or about to start. Pings aren't messages: providers send
// them on unused connections too. Once client messages can't be read, a request
// only counts from the server's first reply. ok is false without a turn observer
// and once server messages can't be read either. Unlike the tap's other methods,
// Activity is safe for concurrent use.
func (w *WebSocket) Activity() (last time.Time, responding, ok bool) {
	a := w.activity
	return a.opened.Add(time.Duration(a.message.Load())), a.responding.Load(), a.known.Load()
}

func (a *webSocketActivity) note() { a.message.Store(int64(time.Since(a.opened))) }

func (a *webSocketActivity) request() {
	a.requested++
	a.update()
}

func (a *webSocketActivity) event(typ string, event object) {
	lane := textValue(event["stream_id"])
	if len(lane) > maxResponseIDBytes || len(a.lanes) == maxResponseIDs {
		a.known.Store(false) // Far beyond what any provider allows.
		return
	}
	steered, running := a.lanes[lane]
	switch typ {
	case "response.created", "response.in_progress":
		if !running || typ == "response.created" {
			a.lanes[lane] = false
			a.requested--
		}
	case "response.steer.accepted":
		a.lanes[lane] = true
	case "error":
		a.requested-- // The reply to a request. A response that fails ends below.
	case "response.completed", "response.done", "response.incomplete", "response.failed", "response.cancelled", "response.canceled":
		id := textValue(obj(event["response"])["id"])
		switch {
		case id != "" && id == a.ended: // Said twice.
		case !running: // It's also the first reply.
			a.requested--
		case !steered:
			delete(a.lanes, lane)
		}
		if len(id) <= maxResponseIDBytes {
			a.ended = id
		}
	}
	a.update()
}

func (a *webSocketActivity) update() {
	a.requested = max(0, a.requested)
	a.responding.Store(a.requested > 0 || len(a.lanes) > 0)
}
