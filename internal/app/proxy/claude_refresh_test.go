package proxy

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestClaudeRefreshRecovery(t *testing.T) {
	const grant = `{"error":"invalid_grant"}`
	for _, tc := range []struct {
		name              string
		status            int
		body              string
		expired, rejected bool
	}{
		{"issuer failure", 503, grant, false, false},
		{"long rate limit", 429, grant, false, false},
		{"rate limited", 429, grant, true, false},
		{"network after rejection", 0, "", false, true},
		{"bad request", 400, `{"error":"invalid_request","error_description":"issuer-canary"}`, false, false},
		{"generic unauthorized", 401, `{"error":{"code":"invalid_grant"}}`, false, false},
		{"forbidden", 403, grant, false, false},
		{"malformed success", 200, `{`, false, false},
		{"ambiguous error", 400, `{"error":"other","error":"invalid_grant"}`, false, false},
		{"trailing data", 400, grant + `{}`, false, false},
		{"oversize", 400, grant + strings.Repeat(" ", claudeVaultMaxBody), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t)
			a := usageTestAccount(t, s, "claude-bin", "slot", "old-access")
			a.ExpiresAt = time.Now().Add(4 * time.Minute).Unix()
			if tc.expired {
				a.ExpiresAt = 0
			}
			must.NoErr(t, s.store.replaceAccount(t.Context(), a, a.Generation))
			calls := 0
			s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != claudeTokenURL {
					t.Fatal("unexpected issuer")
				}
				calls++
				if calls > 1 {
					return nativeUsageFixture(200, `{"access_token":"new-access","refresh_token":"new-refresh","token_type":"Bearer","expires_in":3600}`), nil
				}
				if tc.status == 0 {
					return nil, context.DeadlineExceeded
				}
				resp := nativeUsageFixture(tc.status, tc.body)
				if tc.status == 429 {
					resp.Header.Set("Retry-After", "45")
					if !tc.expired {
						resp.Header.Set("Retry-After", "99999")
					}
				}
				return resp, nil
			}))
			access := func(rejected int64) (string, error) {
				_, token, err := s.boundNativeAccess(t.Context(), s.claudeNative.ca.vaultKey, a.Name, rejected, func(accountRecord) bool { return true }, func() bool { return true })
				return token, err
			}
			var rejected int64
			if tc.rejected {
				rejected = a.Generation
			}
			for range 2 {
				token, err := access(rejected)
				rejected = 0
				if tc.expired || tc.rejected {
					if token != "" || !errors.Is(err, errAccountRefreshLimited) {
						t.Fatalf("unsafe fallback or wrong error: %v", err)
					}
				} else if err != nil || token != "old-access" {
					t.Fatalf("valid fallback unavailable: %v", err)
				}
			}
			current, err := s.store.account(a.Name)
			if err != nil || calls != 1 || current.State != "ready" || current.Generation != a.Generation || !bytes.Equal(current.claudeSharedCipher, a.claudeSharedCipher) || current.refresh.Failure == "" || current.refresh.RetryAfter <= current.Updated {
				t.Fatalf("missing durable cooldown or lost custody: calls=%d err=%v", calls, err)
			}
			if current.refresh.HTTPStatus != tc.status || current.RefreshFailure == "" {
				t.Error("missing sanitized diagnostics")
			}
			if tc.status == 429 {
				want := accountRetryMaximum.Milliseconds()
				if tc.expired {
					want = 45000
				}
				if current.RetryAfter-current.Updated != want || current.RefreshFailure != "rate_limited" {
					t.Error("wrong rate limit cooldown or classification")
				}
			}
			data, err := encodeAccount(current)
			if err != nil || bytes.Contains(data, []byte("issuer-canary")) {
				t.Fatal("unsafe account diagnostics")
			}
			current.refresh.RetryAfter = 0
			must.NoErr(t, s.store.replaceAccount(t.Context(), current, current.Generation))
			if token, err := access(0); err != nil || token != "new-access" || calls != 2 {
				t.Fatalf("retry failed: %v", err)
			}
			next, err := s.store.account(a.Name)
			if err != nil || next.Generation != a.Generation+1 || next.refresh.HTTPStatus != 0 || next.refresh.Failure != "" || next.refresh.RejectedGeneration != 0 || next.refresh.RetryAfter != 0 {
				t.Fatal("successful rotation did not clear refresh failure")
			}
		})
	}
}

func TestClaudeRejectedAccessSurvivesFenceWriteFailure(t *testing.T) {
	s := testService(t)
	a := usageTestAccount(t, s, "claude-bin", "slot", "old-access")
	calls := 0
	s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(*http.Request) (*http.Response, error) { calls++; return nativeUsageFixture(503, ""), nil }))
	access := func(rejected int64) (string, error) {
		_, token, err := s.boundNativeAccess(t.Context(), s.claudeNative.ca.vaultKey, a.Name, rejected, func(accountRecord) bool { return true }, func() bool { return true })
		return token, err
	}
	if token, err := access(0); err != nil || token != "old-access" || calls != 0 {
		t.Fatal("unexpected early refresh")
	}
	must.NoErr(t, must.ErrOf(s.store.db.Exec(`CREATE TRIGGER block_fence BEFORE UPDATE ON accounts WHEN NEW.state='refreshing' BEGIN SELECT RAISE(ABORT,'simulated write failure'); END`)))
	if token, err := access(a.Generation); err == nil || token != "" || calls != 0 {
		t.Fatal("failed fence allowed token use")
	}
	must.NoErr(t, must.ErrOf(s.store.db.Exec(`DROP TRIGGER block_fence`)))
	if token, err := access(0); !errors.Is(err, errAccountRefreshLimited) || token != "" || calls != 1 {
		t.Fatal("reused rejected token after failed fence")
	}
}
