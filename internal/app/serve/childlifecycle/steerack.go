package childlifecycle

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/tools/agentdto"
)

// SteeringQueue is the engine surface acknowledged steering uses.
type SteeringQueue interface {
	QueueSteeringWithStatus(engine.QueuedSteering) (string, engine.SteeringQueueStatus)
}

type steerAckKey struct{ child, steering string }

// SteerAcks binds individual steering commits to one-shot callbacks. The zero
// value is ready to use.
type SteerAcks struct {
	mu   sync.Mutex
	acks map[steerAckKey]func()
}

// Steer queues instructions whose commit triggers onCommit. The callback is
// registered under a host-chosen steering ID before the instruction is
// enqueued, so an immediate commit cannot beat registration. It fires at most
// once and is discarded if the child ends without consuming it.
func (a *SteerAcks) Steer(q SteeringQueue, child, instructions string, onCommit func()) (string, string) {
	if strings.TrimSpace(instructions) == "" || onCommit == nil {
		return "", agentdto.InterventionUndelivered
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", agentdto.InterventionUndelivered
	}
	key := steerAckKey{child: child, steering: "steer_ack_" + hex.EncodeToString(raw[:])}
	a.mu.Lock()
	if a.acks == nil {
		a.acks = make(map[steerAckKey]func())
	}
	a.acks[key] = onCommit
	a.mu.Unlock()
	steeringID, status := q.QueueSteeringWithStatus(engine.QueuedSteering{ID: key.steering, Message: core.UserText(instructions)})
	switch status {
	case engine.SteeringQueueCommitted:
		a.Ack(child, steeringID)
		return steeringID, agentdto.InterventionConsumed
	case engine.SteeringQueueQueued, engine.SteeringQueueAlreadyQueued:
		return steeringID, agentdto.InterventionQueued
	}
	a.mu.Lock()
	delete(a.acks, key)
	a.mu.Unlock()
	return steeringID, agentdto.InterventionUndelivered
}

// Observe acknowledges the steering a child engine reports as committed.
func (a *SteerAcks) Observe(child string, event core.Event) {
	if event.Type == core.EventSteering && event.SteeringStatus == core.SteeringCommitted && event.SteeringID != "" {
		a.Ack(child, event.SteeringID)
	}
}

// Ack consumes a registered acknowledgement exactly once.
func (a *SteerAcks) Ack(child, steering string) {
	key := steerAckKey{child: child, steering: steering}
	a.mu.Lock()
	onCommit := a.acks[key]
	delete(a.acks, key)
	a.mu.Unlock()
	if onCommit != nil {
		onCommit()
	}
}

// Discard drops a child's unconsumed acknowledgements when its engine ends.
func (a *SteerAcks) Discard(child string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for key := range a.acks {
		if key.child == child {
			delete(a.acks, key)
		}
	}
}

// Pending counts registered, unconsumed acknowledgements.
func (a *SteerAcks) Pending() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.acks)
}
