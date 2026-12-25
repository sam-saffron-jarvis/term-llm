package hubhost

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/fxamacker/cbor/v2"
	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/app/serve/mcpweb"
	"github.com/term-llm/term-llm/internal/passkeyauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func hubTestAssertionCredential(t *testing.T) (*ecdsa.PrivateKey, webauthn.Credential) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	must.NoErr(t, err)
	publicKey, err := cbor.Marshal(map[int]any{1: 2, 3: -7, -1: 1, -2: key.X.FillBytes(make([]byte, 32)), -3: key.Y.FillBytes(make([]byte, 32))})
	must.NoErr(t, err)
	return key, webauthn.Credential{ID: []byte("cmd-local-credential"), PublicKey: publicKey, Flags: webauthn.CredentialFlags{UserPresent: true, UserVerified: true}}
}

func hubTestAssertionBody(t *testing.T, key *ecdsa.PrivateKey, credential webauthn.Credential, challenge, origin, rpID string) string {
	t.Helper()
	clientData, err := json.Marshal(map[string]any{"type": "webauthn.get", "challenge": challenge, "origin": origin})
	must.NoErr(t, err)
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 37)
	copy(authData, rpHash[:])
	authData[32] = byte(protocol.FlagUserPresent | protocol.FlagUserVerified)
	binary.BigEndian.PutUint32(authData[33:], 1)
	clientHash := sha256.Sum256(clientData)
	signed := append(append([]byte(nil), authData...), clientHash[:]...)
	digest := sha256.Sum256(signed)
	signature, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	must.NoErr(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"id": encode(credential.ID), "rawId": encode(credential.ID), "type": "public-key", "response": map[string]any{"clientDataJSON": encode(clientData), "authenticatorData": encode(authData), "signature": encode(signature), "userHandle": nil}, "clientExtensionResults": map[string]any{}})
	must.NoErr(t, err)
	return string(body)
}

func beginHubTestLogin(t *testing.T, s *hubServer, remote, returnPath string) (string, *http.Cookie) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"return_path": returnPath})
	must.NoErr(t, err)
	request := httptest.NewRequest(http.MethodPost, s.publicPath("/api/auth/login/begin"), bytes.NewReader(body))
	request.RemoteAddr = remote
	request.Header.Set("Origin", s.passkey.Endpoint.Origin)
	request.Header.Set("Content-Type", "application/json")
	response := webtest.Serve(s.handler().ServeHTTP, request)
	webtest.Status(t, response, http.StatusOK, "begin")
	var options struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &options))
	var ceremony *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == browserauth.LoginCeremonyCookieName {
			ceremony = cookie
		}
	}
	if ceremony == nil || options.PublicKey.Challenge == "" {
		t.Fatalf("begin response missing state: cookies=%v body=%s", response.Result().Cookies(), response.Body.String())
	}
	return options.PublicKey.Challenge, ceremony
}

func hubTestRegistrationBody(t *testing.T, credential webauthn.Credential, challenge, origin, rpID string) string {
	t.Helper()
	clientData, err := json.Marshal(map[string]any{"type": "webauthn.create", "challenge": challenge, "origin": origin})
	must.NoErr(t, err)
	rpHash := sha256.Sum256([]byte(rpID))
	authData := make([]byte, 0, 37+16+2+len(credential.ID)+len(credential.PublicKey))
	authData = append(authData, rpHash[:]...)
	authData = append(authData, byte(protocol.FlagUserPresent|protocol.FlagUserVerified|protocol.FlagAttestedCredentialData), 0, 0, 0, 0)
	authData = append(authData, make([]byte, 16)...)
	length := make([]byte, 2)
	binary.BigEndian.PutUint16(length, uint16(len(credential.ID)))
	authData = append(authData, length...)
	authData = append(authData, credential.ID...)
	authData = append(authData, credential.PublicKey...)
	attestation, err := cbor.Marshal(map[string]any{"fmt": "none", "authData": authData, "attStmt": map[string]any{}})
	must.NoErr(t, err)
	encode := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"id": encode(credential.ID), "rawId": encode(credential.ID), "type": "public-key", "response": map[string]any{"clientDataJSON": encode(clientData), "attestationObject": encode(attestation), "transports": []string{"internal"}}, "clientExtensionResults": map[string]any{}})
	must.NoErr(t, err)
	return string(body)
}

func beginHubTestBootstrapRegistration(t *testing.T, s *hubServer, grant *http.Cookie, name, remote string) (string, *http.Cookie) {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/bootstrap/register/begin", strings.NewReader(`{"display_name":"`+name+`"}`))
	request.RemoteAddr = remote
	request.Header.Set("Origin", s.passkey.Endpoint.Origin)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(grant)
	response := webtest.Serve(s.handler().ServeHTTP, request)
	webtest.Status(t, response, http.StatusOK, "registration begin")
	var options struct {
		PublicKey struct {
			Challenge string `json:"challenge"`
		} `json:"publicKey"`
	}
	must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &options))
	var ceremony *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == browserauth.LoginCeremonyCookieName {
			ceremony = cookie
		}
	}
	if ceremony == nil {
		return "", nil
	}
	return options.PublicKey.Challenge, ceremony
}

func TestHubPasskeyConcurrentBootstrapFinishHasOneWinner(t *testing.T) {
	s := newTestPasskeyHub(t, "")
	verify := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/bootstrap/verify", strings.NewReader(`{"code":"abcdefghijklmnopqrst"}`))
	verify.RemoteAddr = "192.0.2.9:1"
	verify.Header.Set("Origin", s.passkey.Endpoint.Origin)
	verify.Header.Set("Content-Type", "application/json")
	verified := webtest.Serve(s.handler().ServeHTTP, verify)
	webtest.Status(t, verified, http.StatusOK, "verify")
	grant := verified.Result().Cookies()[0]
	challengeA, ceremonyA := beginHubTestBootstrapRegistration(t, s, grant, "A", "192.0.2.9:1")
	challengeB, ceremonyB := beginHubTestBootstrapRegistration(t, s, grant, "B", "192.0.2.9:1")
	_, credentialA := hubTestAssertionCredential(t)
	credentialA.ID = []byte("bootstrap-credential-a")
	_, credentialB := hubTestAssertionCredential(t)
	credentialB.ID = []byte("bootstrap-credential-b")
	bodies := []string{hubTestRegistrationBody(t, credentialA, challengeA, s.passkey.Endpoint.Origin, s.passkey.Endpoint.RPID), hubTestRegistrationBody(t, credentialB, challengeB, s.passkey.Endpoint.Origin, s.passkey.Endpoint.RPID)}
	cookies := []*http.Cookie{ceremonyA, ceremonyB}
	statuses := make(chan int, 2)
	for i := range bodies {
		go func(i int) {
			request := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/bootstrap/register/finish", strings.NewReader(bodies[i]))
			request.RemoteAddr = "192.0.2.9:1"
			request.Header.Set("Origin", s.passkey.Endpoint.Origin)
			request.Header.Set("Content-Type", "application/json")
			request.AddCookie(grant)
			request.AddCookie(cookies[i])
			response := webtest.Serve(s.handler().ServeHTTP, request)
			statuses <- response.Code
		}(i)
	}
	first, second := <-statuses, <-statuses
	if !((first == http.StatusCreated && second == http.StatusConflict) || (second == http.StatusCreated && first == http.StatusConflict)) {
		t.Fatalf("statuses=%d,%d", first, second)
	}
	if count := s.passkey.Store.CredentialCount(); count != 1 {
		t.Fatalf("credential count=%d", count)
	}
}

func TestHubPasskeySignedLoginReplayOriginAndBinding(t *testing.T) {
	var logs strings.Builder
	previousLogWriter := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousLogWriter) })
	s := newTestPasskeyHub(t, "")
	key, credential := hubTestAssertionCredential(t)
	saved, err := s.passkey.Store.CommitFirstCredential(credential, "Local key")
	must.NoErr(t, err)
	challenge, ceremony := beginHubTestLogin(t, s, "192.0.2.1:1", "/")
	body := hubTestAssertionBody(t, key, credential, challenge, s.passkey.Endpoint.Origin, s.passkey.Endpoint.RPID)
	wrongOrigin := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/login/finish", strings.NewReader(body))
	wrongOrigin.RemoteAddr = "192.0.2.1:1"
	wrongOrigin.Header.Set("Origin", "https://evil.example.com")
	wrongOrigin.Header.Set("Content-Type", "application/json")
	wrongOrigin.AddCookie(ceremony)
	wrongResponse := webtest.Serve(s.handler().ServeHTTP, wrongOrigin)
	webtest.Status(t, wrongResponse, http.StatusForbidden, "wrong origin")
	finish := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/login/finish", strings.NewReader(body))
	finish.RemoteAddr = "192.0.2.1:1"
	finish.Header.Set("Origin", s.passkey.Endpoint.Origin)
	finish.Header.Set("Content-Type", "application/json")
	finish.AddCookie(ceremony)
	response := webtest.Serve(s.handler().ServeHTTP, finish)
	webtest.Status(t, response, http.StatusOK, "finish")
	var session *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == browserauth.SessionCookieName {
			session = cookie
		}
	}
	if session == nil || session.Value == "" || session.HttpOnly != true || session.SameSite != http.SameSiteStrictMode {
		t.Fatalf("session cookie=%+v", session)
	}
	if strings.Contains(session.Value, saved.RecordID) {
		t.Fatal("session token is not opaque")
	}
	for _, secret := range []string{challenge, body, session.Value, base64.RawURLEncoding.EncodeToString(credential.ID)} {
		if strings.Contains(logs.String(), secret) || strings.Contains(response.Body.String(), secret) || strings.Contains(finish.URL.String(), secret) {
			t.Fatalf("authentication secret leaked outside protocol response/cookie: %q", secret)
		}
	}
	replay := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/login/finish", strings.NewReader(body))
	replay.RemoteAddr = "192.0.2.1:1"
	replay.Header.Set("Origin", s.passkey.Endpoint.Origin)
	replay.Header.Set("Content-Type", "application/json")
	replay.AddCookie(ceremony)
	replayResponse := webtest.Serve(s.handler().ServeHTTP, replay)
	webtest.Status(t, replayResponse, http.StatusUnauthorized, "replay")
	s.passkey.Limiter = browserauth.NewAuthLimiter(nil)
	challenge, ceremony = beginHubTestLogin(t, s, "198.51.100.1:1", "/")
	body = hubTestAssertionBody(t, key, credential, challenge, s.passkey.Endpoint.Origin, s.passkey.Endpoint.RPID)
	wrongCookie := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/login/finish", strings.NewReader(body))
	wrongCookie.RemoteAddr = "198.51.100.1:1"
	wrongCookie.Header.Set("Origin", s.passkey.Endpoint.Origin)
	wrongCookie.Header.Set("Content-Type", "application/json")
	wrongCookie.AddCookie(&http.Cookie{Name: browserauth.LoginCeremonyCookieName, Value: "different-cookie"})
	wrongCookieResponse := webtest.Serve(s.handler().ServeHTTP, wrongCookie)
	webtest.Status(t, wrongCookieResponse, http.StatusUnauthorized, "wrong binding")
}

func TestHubPasskeyExpiredCeremony(t *testing.T) {
	s := newTestPasskeyHub(t, "")
	_, credential := hubTestAssertionCredential(t)
	must.NoErr(t, must.ErrOf(s.passkey.Store.CommitFirstCredential(credential, "Local key")))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.passkey.Ceremonies = passkeyauth.NewCeremonies(func() time.Time { return now }, nil)
	_, ceremony := beginHubTestLogin(t, s, "203.0.113.1:1", "/")
	now = now.Add(passkeyauth.CeremonyLifetime)
	request := httptest.NewRequest(http.MethodPost, "http://backend/api/auth/login/finish", strings.NewReader(`{}`))
	request.RemoteAddr = "203.0.113.1:1"
	request.Header.Set("Origin", s.passkey.Endpoint.Origin)
	request.Header.Set("Content-Type", "application/json")
	request.AddCookie(ceremony)
	response := webtest.Serve(s.handler().ServeHTTP, request)
	webtest.Status(t, response, http.StatusUnauthorized, "expired ceremony")
}

func TestHubPasskeyLoginReturnsToMCPOAuthCallback(t *testing.T) {
	const callback = "/hub/node/alpha/v1/mcp/oauth/callback"
	const query = "code=test%2Bcode&iss=https%3A%2F%2Fissuer.example&state=test-state"
	const remote = "192.0.2.1:1"
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/v1/mcp/oauth/callback" || r.URL.RawQuery != query {
			t.Errorf("node got %s, want MCP callback with OAuth parameters", r.URL)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	configureTestPasskeyHub(t, s, "/hub")
	key, credential := hubTestAssertionCredential(t)
	must.NoErr(t, must.ErrOf(s.passkey.Store.CommitFirstCredential(credential, "Local key")))
	handler := s.handler()

	request := httptest.NewRequest(http.MethodGet, callback+"?"+query+"&extra=discard", nil)
	request.Header.Set("Sec-Fetch-Site", "cross-site")
	request.Header.Set("Sec-Fetch-Mode", "navigate")
	response := webtest.Serve(handler.ServeHTTP, request)
	login, err := response.Result().Location()
	if err != nil || response.Code != http.StatusSeeOther || login.Path != "/hub/auth/login" {
		t.Fatalf("callback redirect = %d %q, want Hub login", response.Code, response.Header().Get("Location"))
	}

	if response.Header().Get("Cache-Control") != "no-store" || response.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatal("callback redirect lacks cache or referrer protection")
	}
	resume := login.Query().Get("return")
	resumeURL, err := url.Parse(resume)
	if err != nil || resumeURL.Path != callback || len(resumeURL.Query()) != 1 || resumeURL.Query().Get("_term_llm_resume") == "" {
		t.Fatalf("expected an opaque callback return, got %q", resume)
	}
	if strings.Contains(login.String(), "test-state") || strings.Contains(login.String(), "test%2Bcode") {
		t.Fatal("callback fields appeared in the login URL")
	}
	var binding *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == mcpweb.HubOAuthCookie {
			binding = cookie
		}
	}
	if binding == nil || !binding.HttpOnly || binding.Secure != s.passkey.Endpoint.Secure || binding.SameSite != http.SameSiteStrictMode || binding.MaxAge <= 0 {
		t.Fatalf("missing or unsafe browser binding: %v", binding != nil)
	}

	challenge, ceremony := beginHubTestLogin(t, s, remote, resume)
	body := hubTestAssertionBody(t, key, credential, challenge, s.passkey.Endpoint.Origin, s.passkey.Endpoint.RPID)
	finish := httptest.NewRequest(http.MethodPost, "/hub/api/auth/login/finish", strings.NewReader(body))
	finish.RemoteAddr = remote
	finish.Header.Set("Origin", s.passkey.Endpoint.Origin)
	finish.Header.Set("Content-Type", "application/json")
	finish.AddCookie(ceremony)
	response = webtest.Serve(handler.ServeHTTP, finish)
	webtest.Status(t, response, http.StatusOK, "login finish")
	var result struct {
		Redirect string `json:"redirect"`
	}
	must.NoErr(t, json.Unmarshal(response.Body.Bytes(), &result))
	if result.Redirect != resume {
		t.Fatalf("login finish did not return the original opaque continuation: %q", result.Redirect)
	}
	var session *http.Cookie
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == browserauth.SessionCookieName {
			session = cookie
		}
	}
	if session == nil {
		t.Fatal("missing passkey session")
	}
	checkResume := func(path, site string, want int, cookies ...*http.Cookie) {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, path, nil)
		r.Header.Set("Sec-Fetch-Site", site)
		for _, cookie := range cookies {
			r.AddCookie(cookie)
		}
		w := webtest.Serve(handler.ServeHTTP, r)
		webtest.Status(t, w, want, "resumed callback")
	}
	checkResume(resume, "same-origin", http.StatusBadRequest, binding)
	checkResume(resume, "same-origin", http.StatusBadRequest, session)
	checkResume(resume, "cross-site", http.StatusBadRequest, session, binding)
	checkResume(strings.Replace(resume, "/alpha/", "/other/", 1), "same-origin", http.StatusBadRequest, session, binding)
	checkResume(resume, "same-origin", http.StatusNoContent, session, binding)
	checkResume(resume, "same-origin", http.StatusBadRequest, session, binding)
}

func TestHubMCPOAuthCallbackValidationAndExpiry(t *testing.T) {
	const callback = "/node/alpha/v1/mcp/oauth/callback"
	s := newTestPasskeyHub(t, "")
	_, credential := hubTestAssertionCredential(t)
	must.NoErr(t, must.ErrOf(s.passkey.Store.CommitFirstCredential(credential, "Local key")))
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s.passkey.MCPOAuthReturns = passkeyauth.NewCeremonies(func() time.Time { return now }, nil)
	handler := s.handler()
	for _, query := range []string{"code=test&state=test&iss=one&iss=two", "code=test&state=test&error=%ZZ"} {
		r := httptest.NewRequest(http.MethodGet, callback+"?"+query, nil)
		r.Header.Set("Sec-Fetch-Mode", "navigate")
		w := webtest.Serve(handler.ServeHTTP, r)
		if w.Code != http.StatusBadRequest || w.Header().Get("Location") != "" || w.Header().Get("Set-Cookie") != "" {
			t.Fatalf("invalid callback created a continuation: %d %v", w.Code, w.Header())
		}
	}
	r := httptest.NewRequest(http.MethodGet, callback+"?state=test&error=access_denied", nil)
	r.Header.Set("Sec-Fetch-Mode", "navigate")
	w := webtest.Serve(handler.ServeHTTP, r)
	login, err := w.Result().Location()
	if err != nil || w.Code != http.StatusSeeOther || login.Path != "/auth/login" {
		t.Fatalf("valid denial redirect = %d %v", w.Code, err)
	}
	session, err := s.passkey.Sessions.Create(s.passkey.Store.Credentials()[0].RecordID)
	must.NoErr(t, err)
	now = now.Add(passkeyauth.CeremonyLifetime)
	r = httptest.NewRequest(http.MethodGet, login.Query().Get("return"), nil)
	for _, cookie := range w.Result().Cookies() {
		r.AddCookie(cookie)
	}
	r.AddCookie(&http.Cookie{Name: browserauth.SessionCookieName, Value: session.Token})
	w = webtest.Serve(handler.ServeHTTP, r)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "expired OAuth continuation") {
		t.Fatalf("expired OAuth continuation = %d %s", w.Code, w.Body)
	}
}
