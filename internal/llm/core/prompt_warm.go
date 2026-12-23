package core

import (
	"context"
	"time"
)

// MinPromptWarmTokens is the smallest prompt worth keeping cached.
const MinPromptWarmTokens = 2048

// PromptWarm repeats the prompt of one finished provider request without
// acting on any output, so that its prompt cache outlives a slow tool.
type PromptWarm struct {
	Model    string        // wire model
	Started  time.Time     // when the request was sent; the cache lifetime runs from here
	Interval time.Duration // how long after a request the next one is due by default
	// MaxInterval is the longest interval that can still find the cache, or 0
	// if the provider doesn't promise when it expires.
	MaxInterval time.Duration
	DefaultOn   bool // send even if the user hasn't asked for it
	// DefaultMaxRequests limits one tool batch unless the user sets a limit; 0
	// leaves it to the scheduler.
	DefaultMaxRequests int
	// Expect is what one repeat should use, judging by the finished request:
	// the prompt that is cached now, the rest of it, and the most output.
	Expect Usage
	// Send makes exactly one attempt. It must not refresh credentials, follow
	// redirects or change conversation state. Usage can accompany an error.
	Send func(context.Context) (Usage, error)
}

type promptWarmCaptureKey struct{}

// WithPromptWarmCapture asks the provider for a PromptWarm of the request made
// under ctx. Use it for that request only, never for the tools that follow.
func WithPromptWarmCapture(ctx context.Context, capture func(PromptWarm)) context.Context {
	return context.WithValue(ctx, promptWarmCaptureKey{}, capture)
}

// PromptWarmCapture returns the function to call once a request has completed,
// or nil if nobody asked. Providers leave out requests they can't repeat safely.
func PromptWarmCapture(ctx context.Context) func(PromptWarm) {
	capture, _ := ctx.Value(promptWarmCaptureKey{}).(func(PromptWarm))
	return capture
}

// PromptTokens is the size of the whole prompt, cached or not.
func (u Usage) PromptTokens() int { return u.InputTokens + u.CachedInputTokens + u.CacheWriteTokens }

// PromptCacheHit reports whether most of the prompt was read from the cache.
func (u Usage) PromptCacheHit() bool {
	return u.CachedInputTokens > 0 && u.CachedInputTokens*2 >= u.PromptTokens()
}

// PromptWarmRecorder is implemented by a SessionRecordStore that accounts for
// keepalive requests apart from the session's own turns.
type PromptWarmRecorder interface {
	RecordPromptWarm(ctx context.Context, sessionID, model string, usage Usage) error
}

type humanWaitKey struct{}

// WithHumanWait calls begin whenever a tool under ctx starts waiting for a
// person, and the function it returns when the wait ends. Observers nest: an
// agent also notices waits in a sub-agent that runs inside its tool call, but
// not in a detached one.
func WithHumanWait(ctx context.Context, begin func() (end func())) context.Context {
	outer, ok := ctx.Value(humanWaitKey{}).(func() func())
	if !ok {
		return context.WithValue(ctx, humanWaitKey{}, begin)
	}
	return context.WithValue(ctx, humanWaitKey{}, func() func() {
		endOuter, end := outer(), begin()
		return func() { end(); endOuter() }
	})
}

// BeginHumanWait reports that a tool under ctx waits for a person until the
// returned function is called.
func BeginHumanWait(ctx context.Context) (end func()) {
	if begin, ok := ctx.Value(humanWaitKey{}).(func() func()); ok {
		return begin()
	}
	return func() {}
}
