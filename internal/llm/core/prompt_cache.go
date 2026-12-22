package core

import (
	"context"
	"time"
)

type promptCacheLifetimeKey struct{}

type promptCacheLifetime struct {
	sessionID string
	extended  func(context.Context) bool
	used      func(ctx context.Context, at time.Time)
}

// WithPromptCacheLifetime lets a host choose how long a provider keeps the
// prompt cache of sessionID's own requests. Helper requests and sub-agents that
// inherit ctx keep the provider's short default. used, if set, hears about
// other requests that restarted the lifetime of the session's cache.
func WithPromptCacheLifetime(ctx context.Context, sessionID string, extended func(context.Context) bool, used func(ctx context.Context, at time.Time)) context.Context {
	return context.WithValue(ctx, promptCacheLifetimeKey{}, promptCacheLifetime{sessionID, extended, used})
}

// UseExtendedPromptCache reports whether req should be cached for an hour.
// Providers with the ExtendedPromptCache capability call it once for each
// request they send: the host also uses the call to time pauses.
func UseExtendedPromptCache(ctx context.Context, req Request) bool {
	lifetime, ok := ctx.Value(promptCacheLifetimeKey{}).(promptCacheLifetime)
	return ok && !req.Ephemeral && req.SessionID != "" && req.SessionID == lifetime.sessionID && lifetime.extended(ctx)
}

// NotePromptCacheUse reports that a request sent at the given time read req's
// cached prompt, so the session hasn't paused.
func NotePromptCacheUse(ctx context.Context, req Request, at time.Time) {
	lifetime, ok := ctx.Value(promptCacheLifetimeKey{}).(promptCacheLifetime)
	if ok && lifetime.used != nil && req.SessionID == lifetime.sessionID {
		// The tools may have finished, but a busy database must not hold them up.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		lifetime.used(ctx, at)
	}
}
