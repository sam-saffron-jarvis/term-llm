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
	sub, err := srv.ensureEventBroker().subscribe(nil, map[string]struct{}{"usage:root": {}})
	if err != nil {
		t.Fatal(err)
	}
	srv.publishObservedStoreChange(changes[0])
	if len(sub.Events) != 1 {
		t.Fatal("missing descendant event")
	}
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

func TestIdleUsageCatchesUpWithoutFloodingOtherSubscribers(t *testing.T) {
	srv := &serveServer{}
	broker := srv.ensureEventBroker()
	defer broker.Close()
	subscribe := func(after *uint64, channel string) serveEventSubscription {
		t.Helper()
		sub, err := broker.subscribe(after, map[string]struct{}{channel: {}})
		if err != nil {
			t.Fatal(err)
		}
		return sub
	}
	plain := subscribe(nil, "session:root")
	change := session.StoreChange{Kind: session.StoreChangeSessionUsageChanged, SessionID: "root"}
	for range serveEventReplayLimit + 1 {
		srv.publishObservedStoreChange(change)
	}
	if _, seq, _ := broker.Position(); seq != 0 || len(plain.Events) != 0 {
		t.Fatal("idle usage entered replay or live feed")
	}
	// A watcher may have been between long polls. The catch-up belongs to
	// replay too, in case a second watcher reconnects from the same cursor.
	var after uint64
	root := subscribe(&after, "usage:root")
	other := subscribe(&after, "usage:other")
	for _, sub := range []serveEventSubscription{root, other} {
		if len(sub.Replay) != 1 || sub.Latest != 1 || !serveEventRelevant(sub.Replay[0], map[string]struct{}{"usage:root": {}}) {
			t.Fatalf("missing catch-up: %+v", sub)
		}
	}
	srv.publishObservedStoreChange(change)
	if len(root.Events) != 1 || len(other.Events) != 0 || len(plain.Events) != 0 {
		t.Fatal("live usage not limited to interested subscribers")
	}
	if broker.idleCursor(root.ID) != 0 || broker.idleCursor(plain.ID) != 2 {
		t.Fatal("cursor skipped queued work or stalled behind a filtered event")
	}
	if event := <-root.Events; event.Sequence != 2 || broker.idleCursor(root.ID) != 2 {
		t.Fatalf("live event: %+v", event)
	}
	broker.Unsubscribe(root.ID)
	broker.Unsubscribe(other.ID)
	srv.publishObservedStoreChange(change)
	if _, seq, _ := broker.Position(); seq != 2 {
		t.Fatal("broker still watching after last unsubscribe")
	}
}
