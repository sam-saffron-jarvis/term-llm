package agentrun

import (
	"context"
	"errors"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/restart"
)

// StopError attributes a reload grace-period cancellation as an interruption
// rather than a user cancel_agent stop.
func StopError(ctx context.Context, err error) error {
	if err == nil || errors.Is(err, restart.ErrInterrupt) || !errors.Is(context.Cause(ctx), restart.ErrInterrupt) {
		return err
	}
	return fmt.Errorf("%w: %w", restart.ErrInterrupt, err)
}

// TypedTurnLimit reports whether err is an engine turn-budget limit.
func TypedTurnLimit(err error) bool {
	var limit *engine.MaxTurnsExceededError
	return errors.As(err, &limit)
}

// AdmissionError means a child continuation failed before execution began.
type AdmissionError struct{ Err error }

func (e *AdmissionError) Error() string { return e.Err.Error() }
func (e *AdmissionError) Unwrap() error { return e.Err }
