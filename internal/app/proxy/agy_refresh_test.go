package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

func TestSharedGoogleRefreshRecovery(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            int
		reason            string
		expired, rejected bool
	}{
		{"early", 503, "issuer_unavailable", false, false},
		{"expired", 429, "rate_limited", true, false},
		{"rejected", 408, "issuer_unavailable", false, true},
		{"timeout", 0, "network", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t)
			a := usageTestAccount(t, s, "agy-bin", "google", "old-access")
			if !tc.rejected {
				a.ExpiresAt = time.Now().Unix() + 45
			}
			if tc.expired {
				a.ExpiresAt = 0
			}
			if err := s.store.replaceAccount(t.Context(), a, a.Generation); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != agyProxyProvider.tokenURL || r.ParseForm() != nil || r.Form.Get("refresh_token") != "refresh-old-access" {
					t.Error("unexpected refresh request")
				}
				if calls.Add(1) == 1 {
					if tc.status == 0 {
						return nil, context.DeadlineExceeded
					}
					return nativeUsageFixture(tc.status, "issuer-canary"), nil
				}
				return nativeUsageFixture(200, `{"access_token":"new-access","expires_in":3600,"token_type":"Bearer"}`), nil
			}))
			key := s.agyNative.ca.vaultKey
			access := func(rejected int64) (string, error) {
				_, token, err := s.boundNativeAccess(t.Context(), key, a.Name, rejected, func(accountRecord) bool { return true }, func() bool { return true })
				return token, err
			}
			rejected := int64(0)
			if tc.rejected {
				rejected = a.Generation
			}
			for i := 0; i < 2; i++ {
				token, err := access(rejected)
				rejected = 0
				if tc.expired || tc.rejected {
					if token != "" || !errors.Is(err, errAccountRefreshLimited) {
						t.Fatalf("unsafe fallback or wrong error: %v", err)
					}
				} else if token != "old-access" || err != nil {
					t.Fatalf("early fallback: %v", err)
				}
			}
			current, err := s.store.account(a.Name)
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() != 1 || current.State != "ready" || current.Generation != a.Generation || !bytes.Equal(current.claudeSharedCipher, a.claudeSharedCipher) || current.RefreshFailure != tc.reason || current.RetryAfter-current.Updated != 5000 {
				t.Fatal("missing durable cooldown or lost credentials")
			}
			public, _ := json.Marshal(current.AccountInfo)
			if bytes.Contains(public, []byte("canary")) || bytes.Contains(public, []byte("old-access")) {
				t.Fatal("leaked credentials or issuer body")
			}
			if !tc.expired && !tc.rejected {
				if token, err := access(a.Generation); token != "" || !errors.Is(err, errAccountRefreshLimited) {
					t.Fatal("401 during cooldown was ignored")
				}
				if token, _ := access(0); token != "" {
					t.Fatal("retried rejected token")
				}
			}
			current, err = s.store.account(a.Name)
			if err != nil {
				t.Fatal(err)
			}
			current.refresh.RetryAfter = 0
			if err := s.store.replaceAccount(t.Context(), current, current.Generation); err != nil {
				t.Fatal(err)
			}
			if token, err := access(0); err != nil || token != "new-access" || calls.Load() != 2 {
				t.Fatalf("retry failed: %v", err)
			}
			next, err := s.store.account(a.Name)
			if err != nil || next.Generation != a.Generation+1 || next.RefreshFailure != "" || next.refresh.Failures != 0 || next.RetryAfter != 0 || next.refresh.RejectedGeneration != 0 {
				t.Fatal("successful recovery did not reset cooldown")
			}
			secret, err := claudeSharedSecret(key, next)
			if err != nil || secret.Refresh != "refresh-old-access" {
				t.Fatal("lost Google refresh token")
			}
		})
	}
}

func TestNativeRefreshFailurePolicy(t *testing.T) {
	for _, tc := range []struct {
		kind   string
		status int
	}{{"agy-bin", 400}, {"agy-bin", 200}, {"claude-bin", 503}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			s := testService(t)
			a := usageTestAccount(t, s, tc.kind, "slot", "old-access")
			f, err := s.nativeForwarder(nativeProviderForKind(tc.kind))
			if err != nil {
				t.Fatal(err)
			}
			s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(*http.Request) (*http.Response, error) {
				return nativeUsageFixture(tc.status, `{"error":"invalid_grant"}`), nil
			}))
			_, token, err := s.boundNativeAccess(t.Context(), f.ca.vaultKey, a.Name, a.Generation, func(accountRecord) bool { return true }, func() bool { return true })
			if err == nil || token != "" {
				t.Fatal("unexpected fallback")
			}
			current, err := s.store.account(a.Name)
			if err != nil || current.State != "needs_login" || len(current.claudeSharedCipher) != 0 || current.RetryAfter != 0 {
				t.Fatal("expected terminal failure")
			}
		})
	}
}

func TestGoogleRefreshCooldownCap(t *testing.T) {
	var a accountRecord
	for _, seconds := range []int64{5, 10, 20, 40, 80, 120, 120} {
		a.deferRefresh(time.Now())
		if got := a.refresh.RetryAfter - a.Updated; got != seconds*1000 {
			t.Fatalf("got %dms, want %ds", got, seconds)
		}
	}
}

func TestGoogleRefreshRestart(t *testing.T) {
	s := testService(t)
	a := usageTestAccount(t, s, "agy-bin", "google", "old-access")
	s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(*http.Request) (*http.Response, error) { return nativeUsageFixture(503, ""), nil }))
	if _, err := s.store.db.Exec(`CREATE TRIGGER block_restore BEFORE UPDATE ON accounts WHEN OLD.state='refreshing' AND NEW.state='ready' BEGIN SELECT RAISE(ABORT,'simulated interrupted write'); END`); err != nil {
		t.Fatal(err)
	}
	_, token, err := s.boundNativeAccess(t.Context(), s.agyNative.ca.vaultKey, a.Name, a.Generation, func(accountRecord) bool { return true }, func() bool { return true })
	if err == nil || token != "" {
		t.Fatal("used uncommitted fallback")
	}
	if _, err := s.store.db.Exec(`DROP TRIGGER block_restore`); err != nil {
		t.Fatal(err)
	}
	if err := s.store.interruptAccounts(t.Context()); err != nil {
		t.Fatal(err)
	}
	next, err := s.store.account(a.Name)
	if err != nil || next.State != "ready" || next.RefreshFailure != "interrupted" || next.refresh.RejectedGeneration != a.Generation || next.RetryAfter == 0 {
		t.Fatal("restart lost rejection or cooldown")
	}
}
