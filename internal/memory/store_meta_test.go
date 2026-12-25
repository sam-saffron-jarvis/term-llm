package memory

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCommitMetaMergesAndRollsBackTogether(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(Config{Path: filepath.Join(t.TempDir(), "memory.db")})
	must.NoErr(t, err)
	defer store.Close()
	for key, value := range map[string]string{"offset": "9", "at": "2026-12-24T01:00:00Z", "bad": "junk", "gone": "x"} {
		must.NoErr(t, store.SetMeta(ctx, key, value))
	}
	must.NoErr(t, store.CommitMeta(ctx,
		MetaUpdate{Key: "offset", Value: "4", Merge: MetaMaxInt},
		MetaUpdate{Key: "at", Value: "2026-12-24T01:00:00.000000001Z", Merge: MetaMaxTime},
		MetaUpdate{Key: "bad", Value: "3", Merge: MetaMaxInt},
		MetaUpdate{Key: "gone"},
		MetaUpdate{Key: "new", Value: "state"},
	))
	// A failing update must not leave the ones before it behind.
	if err := store.CommitMeta(ctx, MetaUpdate{Key: "new", Value: "partial"}, MetaUpdate{Key: "offset", Value: "x", Merge: MetaMaxInt}); err == nil {
		t.Fatal("malformed checkpoint accepted")
	}
	for key, want := range map[string]string{"offset": "9", "at": "2026-12-24T01:00:00.000000001Z", "bad": "3", "gone": "", "new": "state"} {
		if got, err := store.GetMeta(ctx, key); err != nil || got != want {
			t.Errorf("%s = %q, %v; want %q", key, got, err, want)
		}
	}
}
