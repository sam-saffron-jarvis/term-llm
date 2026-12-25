package stream

import (
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestActivityScopedToStreamAndSession(t *testing.T) {
	ctx, activity := WithActivity(core.ContextWithSessionID(t.Context(), "child"), "child")
	first := TrackActivity(ctx, func() (string, time.Time) { return "thinking", time.Time{} })
	now := time.Now()
	second := TrackActivity(ctx, func() (string, time.Time) { return "retrying", now })
	first()
	defer TrackActivity(core.ContextWithSessionID(ctx, "other"), func() (string, time.Time) { return "other", time.Time{} })()
	if phase, at := activity.Snapshot(); phase != "retrying" || !at.Equal(now) {
		t.Fatalf("wrong stream: %q at %v", phase, at)
	}
	second()
	if phase, _ := activity.Snapshot(); phase != "" {
		t.Fatalf("stale activity: %q", phase)
	}
}
