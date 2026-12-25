package hub

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestStoresBumpChangeFeed(t *testing.T) {
	feed := NewChangeFeed()
	ctx := context.Background()

	attention, err := OpenAttentionProjectionStore(filepath.Join(t.TempDir(), "attention.db"))
	must.NoErr(t, err)
	defer attention.Close()
	attention.Changes = feed
	must.NoErr(t, attention.ReplaceNode(ctx, "alpha", "store", "etag", nil))
	must.NoErr(t, attention.MarkSuccess(ctx, "alpha"))
	if got := feed.Version(); got != 1 {
		t.Fatalf("after attention writes version = %d, want 1 (MarkSuccess must not bump)", got)
	}

	delegations := NewDelegationStore(filepath.Join(t.TempDir(), "delegations.json"))
	delegations.Changes = feed
	must.NoErr(t, delegations.Add(Delegation{ID: "dlg_1", Status: DelegationStatusPending}))
	if got := feed.Version(); got != 2 {
		t.Fatalf("after delegation add version = %d, want 2", got)
	}
}
