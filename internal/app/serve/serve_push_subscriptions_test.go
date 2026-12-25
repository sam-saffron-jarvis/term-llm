package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestPushSubscribeClientKind(t *testing.T) {
	for _, tt := range []struct {
		name       string
		kind       string
		wantKind   string
		wantStatus int
	}{
		{name: "legacy defaults to browser", wantKind: session.PushClientBrowser, wantStatus: http.StatusCreated},
		{name: "browser", kind: "browser", wantKind: session.PushClientBrowser, wantStatus: http.StatusCreated},
		{name: "app", kind: "app", wantKind: session.PushClientApp, wantStatus: http.StatusCreated},
		{name: "unknown", kind: "telegram", wantStatus: http.StatusBadRequest},
		{name: "case sensitive", kind: "APP", wantStatus: http.StatusBadRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := sessiontest.New(t)
			srv := &serveServer{store: store}
			body, err := json.Marshal(map[string]any{
				"endpoint": "https://push.example/sub", "keys": map[string]string{"p256dh": "key", "auth": "auth"},
				"client_kind": tt.kind,
			})
			must.NoErr(t, err)
			rr := webtest.Serve(srv.handlePushSubscribe, webtest.JSON(http.MethodPost, "/v1/push/subscribe", string(body)))
			webtest.Status(t, rr, tt.wantStatus)
			subs, err := store.ListPushSubscriptions(context.Background())
			must.NoErr(t, err)
			if tt.wantStatus == http.StatusBadRequest {
				if len(subs) != 0 {
					t.Fatalf("invalid client kind persisted: %+v", subs)
				}
				return
			}
			if len(subs) != 1 || subs[0].ClientKind != tt.wantKind {
				t.Fatalf("subscriptions = %+v, want one %s subscription", subs, tt.wantKind)
			}
		})
	}
}

func TestPushSubscribeAppReenrollment(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	legacy, err := store.UpsertPushSubscription(ctx, &session.PushSubscription{
		Endpoint: "https://relay.example/sub", KeyP256DH: "key", KeyAuth: "auth",
	})
	must.NoErr(t, err)
	srv := &serveServer{store: store}
	req := webtest.JSON(http.MethodPost, "/v1/push/subscribe", `{"endpoint":"https://relay.example/sub","keys":{"p256dh":"key","auth":"auth"},"client_kind":"app"}`)
	rr := webtest.Serve(srv.handlePushSubscribe, req)
	webtest.Status(t, rr, http.StatusCreated)
	updated, err := store.GetPushSubscription(ctx, legacy.ID)
	must.NoErr(t, err)
	if updated == nil || updated.ClientKind != session.PushClientApp {
		t.Fatalf("reenrollment did not reclassify existing subscription: %+v", updated)
	}
	subs, err := store.ListPushSubscriptions(ctx)
	must.NoErr(t, err)
	if len(subs) != 1 {
		t.Fatalf("reenrollment duplicated subscription: %+v", subs)
	}
}
