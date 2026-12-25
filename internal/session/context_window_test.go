package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestContextWindowPersistence(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t, ":memory:")
	sess := &Session{ID: NewID(), Provider: "provider", Model: "model", LastTotalTokens: 11, LastMessageCount: 2, LastContextWindow: 100}
	must.NoErr(t, store.Create(ctx, sess))
	check := func(total, count, window int) {
		t.Helper()
		got, err := store.Get(ctx, sess.ID)
		must.NoErr(t, err)
		if got.LastTotalTokens != total || got.LastMessageCount != count || got.LastContextWindow != window {
			t.Fatalf("estimate = (%d, %d, %d), want (%d, %d, %d)", got.LastTotalTokens, got.LastMessageCount, got.LastContextWindow, total, count, window)
		}
	}
	check(11, 2, 100)
	wrapped := NewLoggingStore(store, nil)
	for _, change := range []func(){func() { sess.Provider = "changed" }, func() { sess.ProviderKey = "alias" }, func() { sess.Model = "new-model" }} {
		must.NoErr(t, wrapped.UpdateContextEstimate(ctx, sess.ID, 14, 3, 200))
		// Ordinary metadata writes must not replace a newer measurement with a stale snapshot.
		sess.Summary = "updated"
		must.NoErr(t, store.Update(ctx, sess))
		check(14, 3, 200)
		change()
		must.NoErr(t, store.Update(ctx, sess))
		check(14, 3, 0)
	}
	must.NoErr(t, store.UpdateContextEstimate(ctx, sess.ID, 15, 4, 300))
	// A model swap can replace the identity and its reading in one write.
	sess.Model = "target"
	sess.LastTotalTokens, sess.LastMessageCount, sess.LastContextWindow = 16, 5, 400
	must.NoErr(t, wrapped.UpdateWithContextEstimate(ctx, sess))
	check(16, 5, 400)
}
