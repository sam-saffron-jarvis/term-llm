package serve

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	appnotify "github.com/term-llm/term-llm/internal/app/notify"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestCompletionPushCredentialFailureDoesNotMarkStale(t *testing.T) {
	store := sessiontest.New(t)
	ctx := context.Background()
	sub, err := store.UpsertPushSubscription(ctx, &session.PushSubscription{
		Endpoint: "https://push.example.test/one", KeyP256DH: "key", KeyAuth: "auth", VAPIDKeyID: appnotify.WebPushKeyID("public-key"),
	})
	must.NoErr(t, err)
	path := filepath.Join(t.TempDir(), "public-key")
	cfg := &config.Config{}
	cfg.Serve.WebPush.VAPIDPublicKey = "file://" + path
	srv := &serveServer{store: store, cfgRef: cfg}
	if _, err := srv.validateCompletionPushTarget(ctx, sub.ID); err == nil {
		t.Fatal("expected missing key error")
	}
	rec := webtest.Serve(srv.handlePushSubscribe, httptest.NewRequest(http.MethodPost, "/v1/push/subscribe", strings.NewReader(`{}`)))
	webtest.Status(t, rec, http.StatusServiceUnavailable, "subscribe with unavailable key")
	stored, err := store.GetPushSubscription(ctx, sub.ID)
	if err != nil || stored.Status != "active" {
		t.Fatalf("resolution failure mutated subscription: %#v, %v", stored, err)
	}
	must.NoErr(t, os.WriteFile(path, []byte("public-key"), 0o600))
	if id, err := srv.validateCompletionPushTarget(ctx, sub.ID); err != nil || id != sub.ID {
		t.Fatalf("retry = %q, %v", id, err)
	}
	cfg.Serve.WebPush.VAPIDPublicKey = "rotated-key"
	if _, err := srv.validateCompletionPushTarget(ctx, sub.ID); err == nil {
		t.Fatal("expected rotation error")
	}
	stored, err = store.GetPushSubscription(ctx, sub.ID)
	if err != nil || stored.Status != "stale" || stored.LastFailureCode != "vapid_rotated" {
		t.Fatalf("real rotation did not mark stale: %#v, %v", stored, err)
	}
}

func TestRenderIndexHTMLRetriesCredentialFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "public-key")
	cfg := &config.Config{}
	cfg.Serve.WebPush.VAPIDPublicKey = "file://" + path
	srv := &serveServer{cfgRef: cfg}
	if html := string(srv.renderIndexHTML()); strings.Contains(html, "TERM_LLM_VAPID_PUBLIC_KEY") {
		t.Fatal("failed resolution injected a VAPID key")
	}
	must.NoErr(t, os.WriteFile(path, []byte("public-key"), 0o600))
	html := srv.renderIndexHTML()
	if !strings.Contains(string(html), `TERM_LLM_VAPID_PUBLIC_KEY="public-key"`) {
		t.Fatal("successful retry did not inject VAPID key")
	}
	cached := srv.renderIndexHTML()
	if &html[0] != &cached[0] {
		t.Fatal("successful HTML was not cached")
	}
}

func TestCompletionPushEmptyKeysLeaveOutboxPending(t *testing.T) {
	for _, emptyKey := range []string{"public", "private"} {
		t.Run(emptyKey, func(t *testing.T) {
			store := sessiontest.New(t)
			ctx := context.Background()
			sub, err := store.UpsertPushSubscription(ctx, &session.PushSubscription{
				Endpoint: "https://push.example.test/one", KeyP256DH: "key", KeyAuth: "auth", VAPIDKeyID: appnotify.WebPushKeyID("public-key"),
			})
			must.NoErr(t, err)
			path := filepath.Join(t.TempDir(), "empty")
			must.NoErr(t, os.WriteFile(path, nil, 0o600))
			cfg := &config.Config{}
			cfg.Serve.WebPush.VAPIDPublicKey = "public-key"
			cfg.Serve.WebPush.VAPIDPrivateKey = "private-key"
			if emptyKey == "public" {
				cfg.Serve.WebPush.VAPIDPublicKey = "file://" + path
			} else {
				cfg.Serve.WebPush.VAPIDPrivateKey = "file://" + path
			}
			srv := &serveServer{store: store, cfgRef: cfg}
			seedCompletionCandidate(t, srv, store, "response", "session", sub.ID)
			srv.dispatchCompletionPushes()
			pending, err := store.ClaimCompletionNotifications(ctx, "credential-probe", time.Now().Add(10*time.Second), time.Minute, 10)
			if err != nil || len(pending) != 1 || pending[0].AttemptCount != 0 {
				t.Fatalf("empty %s key consumed outbox work: %#v, %v", emptyKey, pending, err)
			}
		})
	}
}
