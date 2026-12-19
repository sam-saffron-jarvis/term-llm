package serve

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/tools"
)

// steerAckKey binds one acknowledgement to one child and steering identity.
type steerAckKey struct{ child, steering string }

// SteerAgentAcknowledged queues steering whose commit triggers onCommit. The
// acknowledgement is registered under a host-chosen steering ID before the
// instruction is enqueued, so an immediate commit cannot beat registration.
// It fires once, from the shared runner event path, and is discarded when the
// engine finishes without consuming it.
func (r *SpawnAgentRunner) SteerAgentAcknowledged(id, instructions string, onCommit func()) (string, string) {
	if strings.TrimSpace(instructions) == "" || onCommit == nil {
		return "", tools.InterventionUndelivered
	}
	r.enginesMu.Lock()
	eng := r.engines[id]
	r.enginesMu.Unlock()
	if eng == nil {
		return "", tools.InterventionUndelivered
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", tools.InterventionUndelivered
	}
	key := steerAckKey{child: id, steering: "steer_ack_" + hex.EncodeToString(raw[:])}
	r.enginesMu.Lock()
	if r.steerAcks == nil {
		r.steerAcks = make(map[steerAckKey]func())
	}
	r.steerAcks[key] = onCommit
	r.enginesMu.Unlock()
	steeringID, status := eng.QueueSteeringWithStatus(engine.QueuedSteering{ID: key.steering, Message: core.UserText(instructions)})
	switch status {
	case engine.SteeringQueueCommitted:
		r.ackSteering(id, steeringID)
		return steeringID, tools.InterventionConsumed
	case engine.SteeringQueueQueued, engine.SteeringQueueAlreadyQueued:
		return steeringID, tools.InterventionQueued
	}
	r.enginesMu.Lock()
	delete(r.steerAcks, key)
	r.enginesMu.Unlock()
	return steeringID, tools.InterventionUndelivered
}

// ackSteering consumes a registered acknowledgement exactly once.
func (r *SpawnAgentRunner) ackSteering(child, steering string) {
	key := steerAckKey{child: child, steering: steering}
	r.enginesMu.Lock()
	onCommit := r.steerAcks[key]
	delete(r.steerAcks, key)
	r.enginesMu.Unlock()
	if onCommit != nil {
		onCommit()
	}
}

// discardSteerAcks drops unconsumed acknowledgements when a child engine ends.
func (r *SpawnAgentRunner) discardSteerAcks(child string) {
	r.enginesMu.Lock()
	for key := range r.steerAcks {
		if key.child == child {
			delete(r.steerAcks, key)
		}
	}
	r.enginesMu.Unlock()
}

// AgentLabelChanged invalidates Web child and activity projections.
func (r *SpawnAgentRunner) AgentLabelChanged(childID, parentID string) {
	if observer, ok := r.currentChildRunObserver().(tools.AgentLabelObserver); ok {
		observer.AgentLabelChanged(childID, parentID)
	}
}

func (r *childRunRegistry) AgentLabelChanged(childID, parentID string) {
	if r != nil {
		r.srv.publishChildrenChanged(childID, parentID, "subagent_label")
	}
}

// observeSteeringCommit routes engine commit events to acknowledgements.
func (s *spawnRunSink) observeSteeringCommit(event core.Event) {
	if s != nil && s.onSteeringCommitted != nil && event.Type == core.EventSteering && event.SteeringStatus == core.SteeringCommitted && event.SteeringID != "" {
		s.onSteeringCommitted(event.SteeringID)
	}
}
