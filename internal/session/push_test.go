package session

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPushSubscriptionLifecyclePreservesCanonicalID(t *testing.T) {
	store := newTestStore(t)
	ctx := context.Background()
	first, err := store.UpsertPushSubscription(ctx, &PushSubscription{
		Endpoint: "https://push.example/one", KeyP256DH: "key-one", KeyAuth: "auth-one", VAPIDKeyID: "vapid-one",
	})
	must.NoErr(t, err)
	second, err := store.UpsertPushSubscription(ctx, &PushSubscription{
		Endpoint: "https://push.example/one", KeyP256DH: "key-two", KeyAuth: "auth-two", VAPIDKeyID: "vapid-two",
	})
	must.NoErr(t, err)
	if first.ID == "" || second.ID != first.ID {
		t.Fatalf("canonical ids first=%q second=%q", first.ID, second.ID)
	}
	if second.KeyP256DH != "key-two" || second.VAPIDKeyID != "vapid-two" || second.Status != "active" {
		t.Fatalf("updated subscription = %#v", second)
	}
	must.NoErr(t, store.MarkPushSubscriptionStale(ctx, first.ID, "http_410", "expired endpoint"))
	stale, err := store.GetPushSubscription(ctx, first.ID)
	if err != nil || stale == nil || stale.Status != "stale" || stale.LastFailureCode != "http_410" {
		t.Fatalf("stale subscription = %#v err=%v", stale, err)
	}
}
