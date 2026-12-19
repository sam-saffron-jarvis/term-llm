package childlifecycle

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/tools/agentdto"
)

type fakeQueue struct {
	status engine.SteeringQueueStatus
	got    engine.QueuedSteering
}

func (q *fakeQueue) QueueSteeringWithStatus(entry engine.QueuedSteering) (string, engine.SteeringQueueStatus) {
	q.got = entry
	return entry.ID, q.status
}

func TestSteerAcksFireOnlyForTheirOwnCommit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      engine.SteeringQueueStatus
		disposition string
		fired       int
		pending     int
	}{
		{"committed immediately", engine.SteeringQueueCommitted, agentdto.InterventionConsumed, 1, 0},
		{"queued", engine.SteeringQueueQueued, agentdto.InterventionQueued, 0, 1},
		{"rejected", engine.SteeringQueueStatus("closed"), agentdto.InterventionUndelivered, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var acks SteerAcks
			fired := 0
			q := &fakeQueue{status: tc.status}
			id, disposition := acks.Steer(q, "child", "focus", func() { fired++ })
			if disposition != tc.disposition || fired != tc.fired || acks.Pending() != tc.pending {
				t.Fatalf("disposition=%q fired=%d pending=%d", disposition, fired, acks.Pending())
			}
			if id != q.got.ID || id == "" {
				t.Fatalf("steering id %q was not the registered id %q", id, q.got.ID)
			}
			commit := core.Event{Type: core.EventSteering, SteeringStatus: core.SteeringCommitted, SteeringID: id}
			acks.Observe("other-child", commit)
			acks.Observe("child", core.Event{Type: core.EventSteering, SteeringID: id})
			if fired != tc.fired {
				t.Fatalf("foreign or uncommitted event fired the ack")
			}
			acks.Observe("child", commit)
			acks.Observe("child", commit)
			if want := tc.fired + tc.pending; fired != want || acks.Pending() != 0 {
				t.Fatalf("fired=%d want %d, pending=%d", fired, want, acks.Pending())
			}
		})
	}
}

func TestSteerAcksDiscardUnconsumedAtTermination(t *testing.T) {
	var acks SteerAcks
	fired := false
	q := &fakeQueue{status: engine.SteeringQueueQueued}
	id, _ := acks.Steer(q, "child", "focus", func() { fired = true })
	acks.Steer(q, "sibling", "focus", func() {})
	acks.Discard("child")
	acks.Ack("child", id)
	if fired || acks.Pending() != 1 {
		t.Fatalf("fired=%t pending=%d", fired, acks.Pending())
	}
	if _, disposition := acks.Steer(q, "child", "  ", func() { fired = true }); disposition != agentdto.InterventionUndelivered || acks.Pending() != 1 {
		t.Fatalf("blank instructions registered: %q", disposition)
	}
}
