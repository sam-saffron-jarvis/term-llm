package core

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The tools' context may have ended, and the host's database may be busy.
func TestNotingPromptCacheUseIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		begin, noted := time.Now(), time.Time{}
		ctx := WithPromptCacheLifetime(t.Context(), "chat", func(context.Context) bool { return false }, func(ctx context.Context, at time.Time) {
			if ctx.Err() != nil {
				t.Error("cancelled with the tools")
			}
			noted = at
			<-ctx.Done()
		})
		ctx, cancel := context.WithCancel(ctx)
		cancel()
		NotePromptCacheUse(ctx, Request{SessionID: "chat"}, begin)
		if took := time.Since(begin); !noted.Equal(begin) || took != 2*time.Second {
			t.Errorf("noted %v and waited %v", noted, took)
		}
		noted = time.Time{}
		NotePromptCacheUse(ctx, Request{SessionID: "helper"}, begin)
		if !noted.IsZero() {
			t.Error("noted another session's request")
		}
	})
}
