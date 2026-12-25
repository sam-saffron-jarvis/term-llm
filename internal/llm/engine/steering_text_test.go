package engine

import (
	"strings"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Steer queues a text steer under a generated ID.
func (e *Engine) Steer(text string) {
	e.QueueSteering(QueuedSteering{Message: core.UserText(text)})
}

// DrainSteeringText empties the queue and returns its texts, one per line.
func (e *Engine) DrainSteeringText() string {
	var texts []string
	for _, entry := range e.DrainSteering() {
		texts = append(texts, entry.DisplayText)
	}
	return strings.Join(texts, "\n")
}
