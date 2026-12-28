package tools

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/swarm"
)

// SwarmMemberOptions configures one fresh, non-spawning swarm member run.
// These bindings are not persisted or passed to continuations.
type SwarmMemberOptions struct {
	SystemSuffix string
	HostTools    []core.Tool
	MaxTurns     int
	Inbox        *swarm.Inbox // Receives board posts that name this member.
}

// childContext detaches ordinary delegated runs, but a swarm member stays
// bound to the swarm invocation even while queued for a native slot.
func (opts *SwarmMemberOptions) childContext(ctx context.Context) (context.Context, context.CancelCauseFunc) {
	if opts == nil {
		ctx = context.WithoutCancel(ctx)
	}
	return context.WithCancelCause(ctx)
}

func (opts *SwarmMemberOptions) capTurns(grant int) int {
	if opts != nil {
		if opts.MaxTurns > 0 {
			grant = min(grant, opts.MaxTurns)
		}
		// The runner and the durable grant must see the same ceiling.
		opts.MaxTurns = grant
	}
	return grant
}

func (opts *SwarmMemberOptions) remainingDepth(parentDepth int) int {
	if opts != nil {
		return 0
	}
	return max(parentDepth-1, 0)
}
