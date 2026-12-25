package stream

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Activity exposes a live provider's phase and last progress to its owner, even
// when the provider isn't emitting display events. Never include model content.
type Activity struct {
	sessionID string
	read      atomic.Pointer[func() (string, time.Time)]
}

type activityKey struct{}

// WithActivity scopes observation to a single child generation.
func WithActivity(ctx context.Context, sessionID string) (context.Context, *Activity) {
	a := &Activity{sessionID: sessionID}
	return context.WithValue(ctx, activityKey{}, a), a
}

// TrackActivity installs a snapshot for this stream only. An old stream's
// cleanup must not clear the next stream's snapshot.
func TrackActivity(ctx context.Context, read func() (string, time.Time)) func() {
	a, _ := ctx.Value(activityKey{}).(*Activity)
	if a == nil || a.sessionID != core.SessionIDFromContext(ctx) {
		return func() {}
	}
	a.read.Store(&read)
	return func() { a.read.CompareAndSwap(&read, nil) }
}

func (a *Activity) Snapshot() (string, time.Time) {
	if a != nil {
		if read := a.read.Load(); read != nil {
			return (*read)()
		}
	}
	return "", time.Time{}
}
