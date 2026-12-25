package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

var bearerAdminSecret = strings.Repeat("a", 64) // testService's admin token

func bearerRequest(s *Service, method, path string, headers map[string][]string) *httptest.ResponseRecorder {
	req := webtest.JSON(method, "http://localhost/_proxy/"+path, `{"name":"ci"}`)
	for name, values := range headers {
		for _, v := range values {
			req.Header.Add(name, v)
		}
	}
	rr := webtest.Serve(s.ServeHTTP, req)
	return rr
}

func bearerHeader(secret string) map[string][]string {
	return map[string][]string{"Authorization": {"Bearer " + secret}}
}

func TestProxyBearerAliasAndStartupPolicy(t *testing.T) {
	s := testService(t)
	if s.opts.Auth != "bearer" {
		t.Fatalf("token alias normalised to %q, want bearer", s.opts.Auth)
	}
	dir := t.TempDir()
	if _, err := Open(Options{Auth: "bearer", StateDir: filepath.Join(dir, "state")}); err == nil || !strings.Contains(err.Error(), "--admin-token-file is required with --auth bearer") {
		t.Fatalf("bearer without secret file: %v", err)
	}
	short := filepath.Join(dir, "short")
	must.NoErr(t, os.WriteFile(short, []byte("too-short"), 0o600))
	if _, err := Open(Options{Auth: "bearer", StateDir: filepath.Join(dir, "state2"), AdminTokenFile: short}); err == nil {
		t.Fatal("weak admin secret accepted")
	}
}

func TestProxyBearerHeaderAuthentication(t *testing.T) {
	s := testService(t)
	for _, test := range []struct {
		name    string
		headers map[string][]string
		want    int
	}{
		{"bearer", bearerHeader(bearerAdminSecret), 200},
		{"lowercase scheme", map[string][]string{"Authorization": {"bearer " + bearerAdminSecret}}, 200},
		{"x-api-key", map[string][]string{"X-Api-Key": {bearerAdminSecret}}, 200},
		{"missing", nil, 401},
		{"wrong", bearerHeader(strings.Repeat("b", 64)), 401},
		{"basic scheme", map[string][]string{"Authorization": {"Basic " + bearerAdminSecret}}, 401},
		{"duplicate authorization", map[string][]string{"Authorization": {"Bearer " + bearerAdminSecret, "Bearer " + bearerAdminSecret}}, 401},
		{"both headers", map[string][]string{"Authorization": {"Bearer " + bearerAdminSecret}, "X-Api-Key": {bearerAdminSecret}}, 401},
		{"admin api key", bearerHeader(adminKeyPrefix + strings.Repeat("0", 64)), 401},
	} {
		t.Run(test.name, func(t *testing.T) {
			rr := bearerRequest(s, "GET", "api/state", test.headers)
			webtest.Status(t, rr, test.want, "state")
			if test.want != 200 {
				return
			}
			var state struct {
				Auth   string `json:"auth"`
				Bearer bool   `json:"bearer"`
				CSRF   string `json:"csrf"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &state); err != nil || state.Auth != "bearer" || !state.Bearer || state.CSRF == "" {
				t.Fatalf("state = %+v, %v", state, err)
			}
		})
	}
	s.manageGate = manageAttempts{} // the full-admin secret is not a provisioning key
	webtest.Status(t, bearerRequest(s, "GET", "manage/v1/routes", bearerHeader(bearerAdminSecret)), 401, "admin secret on manage API")
}

func TestProxyBearerStatusLogoutAndCSRF(t *testing.T) {
	s := testService(t)
	rr := bearerRequest(s, "GET", "api/auth/status", bearerHeader(bearerAdminSecret))
	var status struct {
		Auth   string `json:"auth"`
		Bearer bool   `json:"bearer"`
		CSRF   string `json:"csrf"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &status) != nil || status.Auth != "bearer" || !status.Bearer || status.CSRF == "" {
		t.Fatalf("auth status %d %s", rr.Code, rr.Body)
	}
	csrf := status.CSRF
	rr = bearerRequest(s, "GET", "api/auth/status", nil)
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &status) != nil || status.Bearer || status.CSRF != "" {
		t.Fatalf("unauthenticated status %d %s", rr.Code, rr.Body)
	}
	with := func(extra map[string]string) map[string][]string {
		h := bearerHeader(bearerAdminSecret)
		for k, v := range extra {
			h[k] = []string{v}
		}
		return h
	}
	for _, test := range []struct {
		name  string
		extra map[string]string
		want  int
	}{
		{"browser without CSRF", map[string]string{"Origin": "http://localhost"}, 403},
		{"cross-site fetch", map[string]string{"Sec-Fetch-Site": "cross-site"}, 403},
		{"browser wrong CSRF", map[string]string{"Origin": "http://localhost", "X-CSRF-Token": "wrong"}, 403},
		{"browser with CSRF", map[string]string{"Origin": "http://localhost", "X-CSRF-Token": csrf}, 201},
		{"empty origin with CSRF", map[string]string{"Origin": "", "X-CSRF-Token": csrf}, 403},
		{"non-browser client", nil, 201},
	} {
		t.Run(test.name, func(t *testing.T) {
			if rr := bearerRequest(s, "POST", "api/admin-keys", with(test.extra)); rr.Code != test.want {
				t.Fatalf("mutation = %d, want %d: %s", rr.Code, test.want, rr.Body)
			}
		})
	}
	rr = bearerRequest(s, "POST", "api/logout", bearerHeader(bearerAdminSecret))
	if rr.Code != 200 || len(rr.Result().Cookies()) != 0 {
		t.Fatalf("bearer logout %d cookies=%v", rr.Code, rr.Result().Cookies())
	}
	webtest.Status(t, bearerRequest(s, "GET", "api/state", bearerHeader(bearerAdminSecret)), 200, "header still authenticates after logout")
	// Browser sessions still work alongside the header.
	cookie, cookieCSRF := loginAdmin(t, s)
	if rr := adminRequest(s, "GET", "state", nil, cookie, cookieCSRF); rr.Code != 200 || strings.Contains(rr.Body.String(), `"bearer":true`) {
		t.Fatalf("cookie session state %d", rr.Code)
	}
}

func TestProxyStatusOffersSignInDespiteForeignAuthorization(t *testing.T) {
	s := testService(t)
	for _, headers := range []map[string][]string{
		{"Authorization": {"Basic Zm9vOmJhcg=="}},
		bearerHeader("gateway-jwt-not-the-operator-secret"),
	} {
		rr := bearerRequest(s, "GET", "api/auth/status", headers)
		if rr.Code != 200 || strings.Contains(rr.Body.String(), `"bearer":true`) {
			t.Fatalf("status = %d %s", rr.Code, rr.Body)
		}
	}
	cookie, csrf := loginAdmin(t, s)
	req := httptest.NewRequest("GET", "http://localhost/_proxy/api/state", nil)
	req.Header.Set("Authorization", "Basic Zm9vOmJhcg==")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	rr := webtest.Serve(s.ServeHTTP, req)
	webtest.Status(t, rr, 200, "cookie session with forwarded Basic")
}

func TestProxyBearerThrottlesInvalidSecrets(t *testing.T) {
	s := testService(t)
	bad := bearerHeader(strings.Repeat("b", 64))
	for i := 0; i < 8; i++ {
		if rr := bearerRequest(s, "GET", "api/state", bad); rr.Code != 401 {
			t.Fatalf("bad attempt %d = %d", i, rr.Code)
		}
	}
	if rr := bearerRequest(s, "GET", "api/auth/status", bad); rr.Code != 429 || rr.Header().Get("Retry-After") != "60" {
		t.Fatalf("throttled status = %d", rr.Code)
	}
	webtest.Status(t, bearerRequest(s, "GET", "api/state", bad), 429, "throttled state")
	webtest.Status(t, bearerRequest(s, "GET", "api/state", bearerHeader(bearerAdminSecret)), 200, "valid secret throttled")
}

func TestProxyPasskeyModeAcceptsOperatorBearer(t *testing.T) {
	_, opts := passkeyFixture(t)
	admin := filepath.Join(t.TempDir(), "admin")
	must.NoErr(t, os.WriteFile(admin, []byte(bearerAdminSecret), 0o600))
	opts.StateDir = filepath.Join(t.TempDir(), "state")
	opts.AdminTokenFile = admin
	s, err := Open(opts)
	must.NoErr(t, err)
	t.Cleanup(func() { _ = s.Close() })
	do := func(method, path string, headers map[string][]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://private-backend.invalid/_proxy/api/"+path, strings.NewReader("{}"))
		req.Host = "proxy.example.test"
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header[k] = v
		}
		rr := webtest.Serve(s.ServeHTTP, req)
		return rr
	}
	if rr := do("GET", "state", bearerHeader(bearerAdminSecret)); rr.Code != 200 || !strings.Contains(rr.Body.String(), `"bearer":true`) {
		t.Fatalf("passkey-mode bearer state %d %s", rr.Code, rr.Body)
	}
	rr := do("GET", "auth/status", bearerHeader(bearerAdminSecret))
	var status struct {
		Auth   string `json:"auth"`
		Bearer bool   `json:"bearer"`
		CSRF   string `json:"csrf"`
	}
	if rr.Code != 200 || json.Unmarshal(rr.Body.Bytes(), &status) != nil || status.Auth != "passkey" || !status.Bearer || status.CSRF != s.bearerSessionValue().csrf {
		t.Fatalf("passkey-mode bearer status %d %s", rr.Code, rr.Body)
	}
	// Passkey management needs a passkey session; the operator header never qualifies.
	headers := bearerHeader(bearerAdminSecret)
	headers["X-Csrf-Token"] = []string{status.CSRF}
	headers["Origin"] = []string{passkeyOrigin}
	webtest.Status(t, do("GET", "auth/credentials", headers), 401, "bearer passkey list")
	webtest.Status(t, do("POST", "auth/sessions/revoke", headers), 401, "bearer session revoke")
	login := httptest.NewRequest("POST", "http://private-backend.invalid/_proxy/api/login", strings.NewReader(`{"token":"`+bearerAdminSecret+`"}`))
	login.Host = "proxy.example.test"
	login.Header.Set("Origin", passkeyOrigin)
	login.Header.Set("Content-Type", "application/json")
	rr = webtest.Serve(s.ServeHTTP, login)
	if rr.Code == 200 || len(rr.Result().Cookies()) != 0 {
		t.Fatalf("passkey mode accepted the token login form: %d %v", rr.Code, rr.Result().Cookies())
	}
}

func TestProxyPasskeyModeWithoutOperatorSecretIgnoresHeaders(t *testing.T) {
	s, _ := passkeyFixture(t)
	for _, header := range []map[string][]string{bearerHeader(bearerAdminSecret), {"X-Api-Key": {"anything"}}} {
		req := httptest.NewRequest("GET", "http://private-backend.invalid/_proxy/api/auth/status", nil)
		req.Host = "proxy.example.test"
		for k, v := range header {
			req.Header[k] = v
		}
		rr := webtest.Serve(s.ServeHTTP, req)
		if rr.Code != 200 || strings.Contains(rr.Body.String(), `"bearer":true`) {
			t.Fatalf("status with unconfigured header = %d %s", rr.Code, rr.Body)
		}
	}
}

func TestProxyCookieSessionKeepsOriginRequirementWithHeader(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	for _, key := range []string{bearerAdminSecret, strings.Repeat("b", 64)} {
		req := webtest.JSON("POST", "http://localhost/_proxy/api/admin-keys", `{"name":"ci"}`)
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("X-Api-Key", key)
		req.AddCookie(cookie)
		rr := webtest.Serve(s.ServeHTTP, req)
		webtest.Status(t, rr, 403, "originless cookie mutation with header")
	}
}

func TestProxyRejectsReservedOperatorSecret(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin")
	must.NoErr(t, os.WriteFile(admin, []byte(adminKeyPrefix+strings.Repeat("0", 64)), 0o600))
	if _, err := Open(Options{Auth: "bearer", StateDir: filepath.Join(dir, "state"), AdminTokenFile: admin}); err == nil || !strings.Contains(err.Error(), "admin API key") {
		t.Fatalf("admin API key accepted as operator secret: %v", err)
	}
}

func TestProxyBearerDeviceSetupOwnership(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	defer close(result)
	headers := bearerHeader(bearerAdminSecret)
	rr := bearerRequest(s, "POST", "api/"+chatGPTSetupPath, headers)
	v := readChatGPTSetupReply[deviceSetupChallenge](t, rr, 201)
	path := "api/" + chatGPTSetupPath + "?id=" + v.ID
	webtest.Status(t, bearerRequest(s, "GET", path, headers), 200, "bearer owner")
	cookie, csrf := loginAdmin(t, s)
	if rr := adminRequest(s, "GET", chatGPTSetupPath+"?id="+v.ID, nil, cookie, csrf); rr.Code == http.StatusOK {
		t.Fatal("cookie session observed bearer-owned setup")
	}
	if rr := adminRequest(s, "DELETE", chatGPTSetupPath+"?id="+v.ID, nil, cookie, csrf); rr.Code == http.StatusOK {
		t.Fatal("cookie session cancelled bearer-owned setup")
	}
	webtest.Status(t, bearerRequest(s, "DELETE", path, headers), http.StatusNoContent, "bearer owner cancel")
}
