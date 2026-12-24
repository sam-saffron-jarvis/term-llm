package memory

import (
	"context"
	"path/filepath"
	"testing"
)

func TestCommitMetaMergesAndRollsBackTogether(t *testing.T) {
	ctx := context.Background()
	store, err := NewStore(Config{Path: filepath.Join(t.TempDir(), "memory.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for key, value := range map[string]string{"offset": "9", "at": "2026-12-24T01:00:00Z", "bad": "junk", "gone": "x"} {
		if err := store.SetMeta(ctx, key, value); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.CommitMeta(ctx,
		MetaUpdate{Key: "offset", Value: "4", Merge: MetaMaxInt},
		MetaUpdate{Key: "at", Value: "2026-12-24T01:00:00.000000001Z", Merge: MetaMaxTime},
		MetaUpdate{Key: "bad", Value: "3", Merge: MetaMaxInt},
		MetaUpdate{Key: "gone"},
		MetaUpdate{Key: "new", Value: "state"},
	); err != nil {
		t.Fatal(err)
	}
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
