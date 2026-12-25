package serve

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	webpush "github.com/SherClockHolmes/webpush-go"
	appnotify "github.com/term-llm/term-llm/internal/app/notify"
	servenotification "github.com/term-llm/term-llm/internal/app/serve/notification"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/notification"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

type notificationRecheckStore struct {
	*session.SQLiteStore
	beforeSubscriptionRead func()
}

func (s *notificationRecheckStore) GetPushSubscription(ctx context.Context, id string) (*session.PushSubscription, error) {
	if callback := s.beforeSubscriptionRead; callback != nil {
		s.beforeSubscriptionRead = nil
		callback()
	}
	return s.SQLiteStore.GetPushSubscription(ctx, id)
}

func TestCompletionDispatchRechecksReadAndPresence(t *testing.T) {
	for _, action := range []string{"read", "presence", "optout", "deliver"} {
		t.Run(action, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "sessions.db")
			sqlite := sessiontest.Open(t, path)
			store := &notificationRecheckStore{SQLiteStore: sqlite}
			cfg := &config.Config{}
			cfg.Serve.WebPush.VAPIDPublicKey = "test-key"
			cfg.Serve.WebPush.VAPIDPrivateKey = "test-private"
			s := &serveServer{store: store, cfgRef: cfg}
			sub, err := sqlite.UpsertPushSubscription(context.Background(), &session.PushSubscription{Endpoint: "https://example.invalid/not-used", KeyP256DH: "key", KeyAuth: "auth", VAPIDKeyID: appnotify.WebPushKeyID("test-key")})
			must.NoErr(t, err)
			candidate := seedCompletionCandidate(t, s, sqlite, "final", "session", sub.ID)
			db, err := sql.Open("sqlite", path)
			must.NoErr(t, err)
			defer db.Close()
			must.NoErr(t, must.ErrOf(db.Exec(`UPDATE completion_push_outbox SET next_attempt_at='2000-01-01 00:00:00'`)))
			store.beforeSubscriptionRead = func() {
				switch action {
				case "read":
					_, err = sqlite.MarkAttentionSeen(context.Background(), candidate.SessionID, candidate.StoreInstanceID, candidate.AttentionSeq)
				case "presence":
					err = sqlite.UpdateNotificationPresence(context.Background(), session.NotificationPresence{Version: 2, WindowID: candidate.WindowID, DocumentID: candidate.DocumentID, SubscriptionID: sub.ID, Source: candidate.Source, Sequence: 2, Active: true, ExpiresAt: time.Now().Add(time.Minute)})
				case "optout":
					err = sqlite.DeletePushSubscriptionByID(context.Background(), sub.ID)
				}
				must.NoErr(t, err)
			}
			sends := 0
			s.dispatchCompletionPushesWithSender(context.Background(), time.Second, func(_ context.Context, got *session.PushSubscription, payload []byte, opts *webpush.Options) (int, time.Duration, error) {
				sends++
				var envelope completionPushPayload
				must.NoErr(t, json.Unmarshal(payload, &envelope))
				if got.ID != sub.ID || envelope.Version != 2 || envelope.Kind != "completion" || envelope.WindowID != candidate.WindowID || envelope.AttentionSeq != candidate.AttentionSeq || envelope.StoreInstanceID != candidate.StoreInstanceID || envelope.TurnID == "" {
					t.Fatalf("lost owner/read identity: %+v", envelope)
				}
				if opts.Topic != notification.Topic(envelope.EventID) || opts.RecordSize != 2048 {
					t.Fatalf("unstable topic/record: %+v", opts)
				}
				return http.StatusCreated, 0, nil
			})
			want := 0
			if action == "deliver" {
				want = 1
			}
			if sends != want {
				t.Fatalf("sends=%d, want%d", sends, want)
			}
			if action == "presence" {
				var status string
				var seen int64
				must.NoErr(t, db.QueryRow(`SELECT status FROM completion_push_outbox`).Scan(&status))
				must.NoErr(t, db.QueryRow(`SELECT seen_through_seq FROM session_attention`).Scan(&seen))
				if status != "pending" || seen != 0 {
					t.Fatalf("presence faked read/consumed event: status=%s seen=%d", status, seen)
				}
			}
		})
	}
}

func TestNotificationPresenceHTTPBindingAndFailClosedOrigin(t *testing.T) {
	store := sessiontest.New(t)
	cfg := &config.Config{}
	cfg.Serve.WebPush.VAPIDPublicKey = "test-key"
	s := &serveServer{store: store, cfgRef: cfg}
	sub, err := store.UpsertPushSubscription(context.Background(), &session.PushSubscription{Endpoint: "https://example.invalid/enrolled", KeyP256DH: "key", KeyAuth: "auth", VAPIDKeyID: appnotify.WebPushKeyID("test-key")})
	must.NoErr(t, err)
	p := session.NotificationPresence{Version: 2, Source: "/node/Studio", WindowID: "window_owner", DocumentID: "document_owner", SubscriptionID: sub.ID, Sequence: 1, Active: true, ExpiresAt: time.Now().Add(time.Minute)}
	send := func(p session.NotificationPresence) *httptest.ResponseRecorder {
		body, _ := json.Marshal(p)
		r := webtest.JSON(http.MethodPost, "/v1/push/presence", string(body))
		w := httptest.NewRecorder()
		s.notifications.HandlePresence(s, w, r)
		return w
	}
	webtest.Status(t, send(p), 200, "presence")
	p.DocumentID = "document_clone"
	p.Sequence = 2
	webtest.Status(t, send(p), 409, "clone stole live window")
	for _, source := range []string{"https://elsewhere.invalid/ui", "//elsewhere/ui", "/ui/../bad", "/ui/%2e%2e/bad", "/ui?x=1", "/ui#frag", "/ui%5cbad"} {
		if servenotification.ValidSource(source) {
			t.Errorf("unsafe source accepted: %s", source)
		}
	}
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
	r.Header.Set("X-Term-LLM-UI-Version", "test")
	r.Header.Set(requestPushSubscriptionHeader, sub.ID)
	if origin := s.notifications.Origin(s, r, isFirstPartyUIResponseRequest(r)); origin.SubscriptionID != "" {
		t.Fatal("legacy subscription acquired automatic authority")
	}
	r.Header.Set(servenotification.VersionHeader, "2")
	r.Header.Set(servenotification.WindowHeader, "window_owner")
	r.Header.Set(servenotification.DocumentHeader, "document_owner")
	r.Header.Set(servenotification.SourceHeader, "/node/Studio")
	if origin := s.notifications.Origin(s, r, isFirstPartyUIResponseRequest(r)); origin.Source != "/node/Studio" || origin.WindowID != "window_owner" {
		t.Fatalf("lost public owner scope: %+v", origin)
	}
}
