package proxy

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/deviceflow"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const chatGPTSetupPath = "chatgpt/setup"

func mockSetupPoll(s *Service, poll deviceflow.Poll) {
	s.deviceSetup.start = func(context.Context, string, http.RoundTripper) (deviceflow.Challenge, deviceflow.Poll, error) {
		return deviceflow.Challenge{VerificationURL: oauth.ChatGPTDeviceVerificationURL, UserCode: "TEST-DEVICE"}, poll, nil
	}
}

func fakeChatGPTSetup(s *Service) chan deviceflow.Credentials {
	result := make(chan deviceflow.Credentials, 1)
	mockSetupPoll(s, func(ctx context.Context) (deviceflow.Credentials, error) {
		select {
		case v := <-result:
			return v, nil
		case <-ctx.Done():
			return deviceflow.Credentials{}, ctx.Err()
		}
	})
	return result
}

func chatGPTSetupTestCredentials() deviceflow.Credentials {
	return deviceflow.Credentials{AccessToken: "fixture-access-token", RefreshToken: "fixture-refresh-token", AccountID: "fixture-account-id", ExpiresAt: time.Now().Add(time.Hour).Unix()}
}

func readChatGPTSetupReply[T any](t *testing.T, w *httptest.ResponseRecorder, want int) T {
	t.Helper()
	var v T
	if w.Code != want || json.Unmarshal(w.Body.Bytes(), &v) != nil {
		t.Fatalf("got HTTP %d %s, want %d and valid JSON", w.Code, w.Body, want)
	}
	for _, private := range []string{"fixture-access-token", "fixture-refresh-token", "fixture-account-id", "fixture-private-error"} {
		if strings.Contains(w.Body.String(), private) {
			t.Fatal("setup response contains private information")
		}
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("setup response may be cached")
	}
	return v
}

func startChatGPTSetupTest(t *testing.T, s *Service, cookie *http.Cookie, csrf string, in deviceSetupInput) string {
	t.Helper()
	w := adminRequest(s, "POST", chatGPTSetupPath, in, cookie, csrf)
	v := readChatGPTSetupReply[deviceSetupChallenge](t, w, 201)
	if v.ID == "" || v.VerificationURL != oauth.ChatGPTDeviceVerificationURL || v.UserCode != "TEST-DEVICE" {
		t.Fatalf("invalid device challenge: %+v", v)
	}
	return chatGPTSetupPath + "?id=" + v.ID
}

func deviceSetupStatusTest(t *testing.T, s *Service, cookie *http.Cookie, path string, want deviceSetupStatus) {
	t.Helper()
	got := readChatGPTSetupReply[deviceSetupStatus](t, adminRequest(s, "GET", path, nil, cookie, ""), 200)
	if got != want {
		t.Fatalf("setup status %+v, want %+v", got, want)
	}
}

func TestChatGPTSetupProvisionsRouteAndAccountOnly(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	admin, csrf := loginAdmin(t, s)
	path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{})
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "pending"})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "connected", Route: "chatgpt"})
	webtest.Status(t, adminRequest(s, "DELETE", path, nil, admin, csrf), 409, "cancel after commit")
	must.NoErr(t, s.Close())
	restarted, err := Open(s.opts)
	must.NoErr(t, err)
	defer restarted.Close()
	admin, _ = loginAdmin(t, restarted)
	webtest.Status(t, adminRequest(restarted, "GET", path, nil, admin, ""), 404, "attempt status survived restart")
	bearer := Auth{Header: "Authorization", Prefix: "Bearer "}
	want := []Route{
		{Name: "chatgpt", Provider: "chatgpt", Profile: "chatgpt", LocalPrefix: "/chatgpt/", Account: "chatgpt", Enabled: true, Upstream: "https://chatgpt.com/backend-api/codex", CallerAuth: bearer, Usage: "auto", Billing: "plan", WebSocket: true},
		// Clients bind dictation, usage, embeddings and live by these fixed names.
		{Name: "chatgpt-backend", Provider: "chatgpt", Profile: "chatgpt-backend", LocalPrefix: "/chatgpt-backend/", Account: "chatgpt", Enabled: true, Upstream: "https://chatgpt.com/backend-api", CallerAuth: bearer, Billing: "plan"},
		{Name: "chatgpt-openai", Provider: "chatgpt", Profile: "chatgpt-openai", LocalPrefix: "/chatgpt-openai/", Account: "chatgpt", Enabled: true, Upstream: "https://api.openai.com/v1", CallerAuth: bearer, Billing: "unspecified", WebSocket: true},
	}
	if got := restarted.snap.config.Routes; !reflect.DeepEqual(got, want) {
		t.Fatalf("persisted route = %+v", got)
	}
	if p := restarted.snap.config.Providers["chatgpt"]; p.Label != "ChatGPT" {
		t.Fatalf("first ChatGPT setup did not persist the canonical provider: %+v", p)
	}
	if a, err := restarted.store.account("chatgpt"); err != nil || a.Kind != "chatgpt" || a.State != "ready" || a.Generation != 1 || a.credentials.AccessToken != "fixture-access-token" {
		t.Fatal("account not durably activated with the route")
	}
	if callers, err := restarted.store.callers(); err != nil || len(callers) != 0 {
		t.Fatal("route setup must not issue a client or grant")
	}
}

// A named duplicate uses its own companion prefixes and cannot adopt
// existing routes just because they use the built-in companion name.
func TestChatGPTSetupUsesDistinctCompanions(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	admin, csrf := loginAdmin(t, s)
	existing := Route{Name: "chatgpt-backend", LocalPrefix: "/chatgpt-backend/", Enabled: false, Upstream: "https://example.test/v1"}
	configure(t, s, Config{Routes: []Route{existing}}, nil)
	path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{Name: "work"})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "connected", Route: "work"})
	var names []string
	for _, r := range s.snap.config.Routes {
		names = append(names, r.Name+"@"+r.Account)
	}
	if want := []string{"chatgpt-backend@", "work@work", "work-backend@work", "work-openai@work"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("routes = %v, want %v", names, want)
	}
}

func TestChatGPTSetupCollisionAndRollback(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	admin, csrf := loginAdmin(t, s)
	manual := Route{Name: "manual", LocalPrefix: "/chatgpt/sub/", Enabled: false, Upstream: "https://example.test/v1"}
	configure(t, s, Config{Routes: []Route{manual}}, nil)
	for _, name := range []string{"manual", "chatgpt", "assets"} {
		w := adminRequest(s, "POST", chatGPTSetupPath, deviceSetupInput{Name: name}, admin, csrf)
		if w.Code != 409 {
			t.Fatalf("collision %q: %d %s", name, w.Code, w.Body)
		}
	}
	path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{Name: "alternate"})
	// Introduce a collision through the real config API after the user is sent
	// to OpenAI. Completion must recheck the live configuration.
	manual.LocalPrefix = "/alternate/"
	w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{manual}}, admin, csrf)
	webtest.Status(t, w, 200, "config update")
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "failed", Error: "This route prefix is reserved or overlaps an existing route; choose a different name"})

	previous := s.snap
	_, err := s.store.db.Exec(`CREATE TRIGGER refuse_chatgpt_config BEFORE UPDATE ON configuration BEGIN SELECT RAISE(FAIL,'fixture-private-error'); END`)
	must.NoErr(t, err)
	path = startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{Name: "new"})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "failed", Error: "Could not save the ChatGPT route and account; existing configuration is unchanged"})
	if _, err := s.store.account("new"); !errors.Is(err, sql.ErrNoRows) || s.snap != previous {
		t.Fatal("failed config commit published or retained part of the setup")
	}
	_, persistedRevision, _, err := s.store.load()
	if err != nil || persistedRevision != previous.revision {
		t.Fatalf("failed setup changed the durable config revision: %d, %v", persistedRevision, err)
	}
}

func TestChatGPTSetupAuthorizationCancellationAndExpiry(t *testing.T) {
	for _, action := range []string{"cancel", "logout", "expire", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			s := testService(t)
			fakeChatGPTSetup(s)
			// Even if the issuer returns credentials alongside local cancellation,
			// the transaction must be fenced. No network requests occur.
			approval := make(chan struct{})
			mockSetupPoll(s, func(ctx context.Context) (deviceflow.Credentials, error) {
				select {
				case <-approval:
				case <-ctx.Done():
				}
				return chatGPTSetupTestCredentials(), nil
			})
			admin, csrf := loginAdmin(t, s)
			outsider, outsiderCSRF := loginAdmin(t, s)
			req := func(method, path string, cookie *http.Cookie, token string, want int) {
				t.Helper()
				w := adminRequest(s, method, path, deviceSetupInput{}, cookie, token)
				if w.Code != want {
					t.Fatalf("%s %s: %d, want %d: %s", method, path, w.Code, want, w.Body)
				}
			}
			req("POST", chatGPTSetupPath, nil, "", 401)
			req("POST", chatGPTSetupPath, admin, "", 403)
			path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{})
			req("POST", chatGPTSetupPath, outsider, outsiderCSRF, 409)
			req("GET", path, outsider, "", 404)
			req("DELETE", path, outsider, outsiderCSRF, 404)
			req("DELETE", path, admin, "", 403)
			switch action {
			case "cancel":
				req("DELETE", path, admin, csrf, 204)
				req("GET", path, admin, "", 404)
			case "logout":
				req("POST", "logout", admin, csrf, 200)
				req("GET", path, admin, "", 401)
			case "expire":
				s.deviceSetup.mu.Lock()
				for _, a := range s.deviceSetup.attempts {
					a.expires = time.Now().Add(-time.Second)
				}
				s.deviceSetup.mu.Unlock()
				deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "failed", Error: "ChatGPT sign-in expired; start again"})
			case "shutdown":
				must.NoErr(t, s.Close())
			}
			close(approval)
			s.deviceSetup.workers.Wait()
			if action == "shutdown" {
				var err error
				s, err = Open(s.opts)
				must.NoErr(t, err)
				defer s.Close()
			}
			if _, err := s.store.account("chatgpt"); !errors.Is(err, sql.ErrNoRows) || len(s.snap.routes) != 0 {
				t.Fatal("late OAuth completion mutated proxy after cancellation")
			}
		})
	}
}

func TestChatGPTSetupReconnectPreservesFileAndGrants(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	admin, csrf := loginAdmin(t, s)
	old := accountRecord{AccountInfo: AccountInfo{Name: "subscription", Kind: "chatgpt", Generation: 3, State: "ready"}, identityVersion: 2, credentials: accountCredentials{AccountID: "fixture-account-id"}}
	must.NoErr(t, s.store.replaceAccount(context.Background(), old, 0))
	webtest.Status(t, adminRequest(s, "DELETE", "accounts", accountInput{Name: old.Name}, admin, csrf), 200, "sign out")
	if a, err := s.store.account(old.Name); err != nil || a.credentials.AccountID != "" || a.identityHash == "" {
		t.Fatal("sign out should retain only an identity digest for a later reconnect")
	}
	s.opts.ConfigFile = filepath.Join(t.TempDir(), "proxy.yaml")
	file := []byte("providers: {custom: {label: Custom}}\nroutes:\n- name: custom\n  provider: custom\n  local_prefix: /custom/\n  upstream: https://chatgpt.com/backend-api\n  account: subscription\n  allow: [GET /wham/usage]\n")
	must.NoErr(t, os.WriteFile(s.opts.ConfigFile, file, 0600))
	webtest.Status(t, adminRequest(s, "POST", "reload", nil, admin, csrf), 200, "reload")
	webtest.Status(t, adminRequest(s, "POST", chatGPTSetupPath, deviceSetupInput{}, admin, csrf), 409, "provision in file mode")
	previous := s.snap
	token := caller(t, s, "custom")
	stream, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	s.sockets.Store("old-generation", &activeSocket{account: "subscription", cancel: cancel})
	defer s.sockets.Delete("old-generation")
	path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{Account: "subscription"})
	other := chatGPTSetupTestCredentials()
	other.AccountID = "different-workspace"
	result <- other
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "failed", Error: "Sign in to the original ChatGPT account and workspace, or create a separate route"})
	if a, err := s.store.account(old.Name); err != nil || a.State != "needs_login" || a.Generation != 4 || context.Cause(stream) != nil {
		t.Fatal("a different ChatGPT identity changed existing custody or closed streams")
	}
	path = startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{Account: "subscription"})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "connected", Route: "custom"})
	if s.snap != previous || context.Cause(stream) != errSocketRevoked {
		t.Fatal("reconnect altered the route snapshot or left a prior identity stream open")
	}
	must.NoErr(t, must.ErrOf(s.store.authorize(token, s.snap.routes[0])), "reconnect lost the existing client grant")
	if a, err := s.store.account(old.Name); err != nil || a.State != "ready" || a.Generation != 5 || a.identityVersion != 4 || a.credentials.RefreshToken != "fixture-refresh-token" {
		t.Fatal("reconnect did not replace account custody and advance its identity epoch")
	}
	if data, err := os.ReadFile(s.opts.ConfigFile); err != nil || string(data) != string(file) {
		t.Fatal("reconnect modified the mounted route file")
	}
}

func TestChatGPTSetupDeviceUnavailable(t *testing.T) {
	s := testService(t)
	fakeChatGPTSetup(s)
	s.deviceSetup.start = func(context.Context, string, http.RoundTripper) (deviceflow.Challenge, deviceflow.Poll, error) {
		return deviceflow.Challenge{}, nil, oauth.ErrChatGPTDeviceCodeNotEnabled
	}
	admin, csrf := loginAdmin(t, s)
	w := adminRequest(s, "POST", chatGPTSetupPath, deviceSetupInput{}, admin, csrf)
	got := readChatGPTSetupReply[map[string]string](t, w, 409)
	if !strings.Contains(got["error"], "device code settings") {
		t.Fatal("device-code settings hint missing")
	}
}

func TestChatGPTSetupPasskeyRevocationBeforeCommit(t *testing.T) {
	s, _ := passkeyFixture(t)
	result := fakeChatGPTSetup(s)
	initiator := newPasskeyBrowser(t, s)
	_, reauth := bootstrapPasskey(t, initiator)
	reauth("reauth", 1)
	w := initiator.send("POST", chatGPTSetupPath, deviceSetupInput{}, 201)
	id := readChatGPTSetupReply[deviceSetupChallenge](t, w, 201).ID
	initiator.send("POST", "logout", nil, 200)
	initiator.send("GET", chatGPTSetupPath+"?id="+id, nil, 401)
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	if _, err := s.store.account("chatgpt"); !errors.Is(err, sql.ErrNoRows) || len(s.snap.routes) != 0 {
		t.Fatal("a revoked passkey session committed a ChatGPT setup")
	}
}

func TestChatGPTSetupPasskeyAndSafeIssuerFailure(t *testing.T) {
	s, _ := passkeyFixture(t)
	fakeChatGPTSetup(s)
	mockSetupPoll(s, func(context.Context) (deviceflow.Credentials, error) {
		return deviceflow.Credentials{}, errors.New("fixture-private-error")
	})
	b := newPasskeyBrowser(t, s)
	_, _ = bootstrapPasskey(t, b)
	w := b.send("POST", chatGPTSetupPath, deviceSetupInput{}, 201)
	id := readChatGPTSetupReply[deviceSetupChallenge](t, w, 201).ID
	s.deviceSetup.workers.Wait()
	w = b.send("GET", chatGPTSetupPath+"?id="+id, nil, 200)
	status := readChatGPTSetupReply[deviceSetupStatus](t, w, 200)
	if status.Status != "failed" || status.Error == "" {
		t.Fatalf("issuer failure did not produce a safe error: %+v", status)
	}
}
