package serve

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// A cost view of any ancestor hears about delegated work, and a page that never
// asked for usage hears nothing.
func TestUsageChangesReachWatchedAncestors(t *testing.T) {
	ctx := t.Context()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, s := range []session.Session{{ID: "root"}, {ID: "child", ParentID: "root"}, {ID: "grandchild", ParentID: "child"}, {ID: "sibling", ParentID: "root"}} {
		if err := store.Create(ctx, &s); err != nil {
			t.Fatal(err)
		}
	}
	cursor, err := store.StoreChangeCursor(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := store.RecordModelUsage(ctx, "grandchild", session.NewModelUsage("m", session.ModelUsageMain, core.Usage{InputTokens: 1}, 1, 0)); err != nil {
			t.Fatal(err)
		}
	}
	changes, err := store.ListStoreChanges(ctx, cursor, 100)
	if err != nil {
		t.Fatal(err)
	}
	changes = coalesceObservedStoreChanges(changes)
	if len(changes) != 1 || changes[0].Kind != session.StoreChangeSessionUsageChanged || changes[0].SessionID != "grandchild" {
		t.Fatalf("changes = %+v", changes)
	}
	srv := &serveServer{store: store}
	sub, err := srv.ensureEventBroker().Subscribe(nil)
	if err != nil {
		t.Fatal(err)
	}
	srv.publishObservedStoreChange(changes[0])
	event := <-sub.Events
	for channel, want := range map[string]bool{
		"usage:grandchild": true, "usage:child": true, "usage:root": true,
		"usage:sibling": false, "session:grandchild": false, "usage:": false,
	} {
		if got := serveEventRelevant(event, map[string]struct{}{channel: {}}); got != want {
			t.Errorf("%s: relevant = %t, want %t", channel, got, want)
		}
	}
}
