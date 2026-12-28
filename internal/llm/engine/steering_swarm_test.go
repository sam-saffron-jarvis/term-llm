package engine

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

type flushRecorder struct {
	core.Provider
	interrupts, boundaries int
}

func (f *flushRecorder) RequestInlineFlush()              { f.interrupts++ }
func (f *flushRecorder) SupportsInlineFlush() bool        { return true }
func (f *flushRecorder) RequestBoundaryFlush(func() bool) { f.boundaries++ }

func TestSwarmSteeringWaitsForBoundary(t *testing.T) {
	for origin, want := range map[SteeringOrigin][2]int{
		SteeringOriginSwarm: {0, 1},
		SteeringOriginUser:  {1, 0},
	} {
		p := &flushRecorder{}
		e := &Engine{provider: p}
		e.BeginSteeringRunForTest(true)
		e.QueueSteering(QueuedSteering{Origin: origin, Message: core.UserText("hi")})
		if got := [2]int{p.interrupts, p.boundaries}; got != want {
			t.Errorf("%s: interrupts, boundary requests = %v, want %v", origin, got, want)
		}
	}
}

func TestUpdateSteeringKeepsQueueFilled(t *testing.T) {
	e := &Engine{provider: &flushRecorder{}}
	e.BeginSteeringRunForTest(true)
	id := e.QueueSteering(QueuedSteering{Origin: SteeringOriginSwarm, Message: core.UserText("one")})
	if !e.UpdateSteering(id, core.UserText("one, two"), "") || !e.hasPendingSteering() {
		t.Fatal("queued message was not updated")
	}
	if got := e.DrainSteering(); len(got) != 1 || got[0].ID != id || core.MessageText(got[0].Message) != "one, two" {
		t.Fatalf("drained %+v", got)
	}
	if e.UpdateSteering(id, core.UserText("late"), "") {
		t.Fatal("updated a message the engine had already taken")
	}
}
