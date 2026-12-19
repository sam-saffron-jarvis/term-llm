package exchange

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func refreshFixture(t *testing.T, refreshTok, clientSecret string) (Config, string) {
	t.Helper()
	payload := map[string]any{
		"token":           "ya29.stale-ignored-token",
		"refresh_token":   refreshTok,
		"token_uri":       "https://evil.example/must-not-be-used",
		"client_id":       "764086051850-colab-fixture.apps.googleusercontent.com",
		"client_secret":   clientSecret,
		"scopes":          []string{"openid", "https://www.googleapis.com/auth/colaboratory"},
		"universe_domain": "googleapis.com",
		"account":         "private-user@example.test",
		"expiry":          "2026-01-01T00:00:00Z",
	}
	if clientSecret == "" {
		delete(payload, "client_secret")
	}
	data, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Type:          TypeRefreshToken,
		Secret:        "colab-oauth",
		TokenURL:      googleTokenURL,
		AllowedOrigin: colabAllowedOrigin,
	}
	return cfg, string(data)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestRefreshTokenRoundTrip(t *testing.T) {
	cfg, secret := refreshFixture(t, "1//fixture-refresh-a", "fixture-client-secret")
	keys, pub := Fields("json", secret)
	if len(keys) != 0 || !slices.Equal(pub, []string{"client_id"}) {
		t.Fatalf("unexpected secret metadata: keys=%v pub=%v", keys, pub)
	}
	src, err := Compile(cfg, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	if src.Status().Issuer != "764086051850-colab-fixture.apps.googleusercontent.com" {
		t.Fatalf("unexpected issuer: %q", src.Status().Issuer)
	}
	var calls atomic.Int32
	src.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost || r.URL.String() != googleTokenURL {
			t.Errorf("unexpected token request: %s %s", r.Method, r.URL)
		}
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.PostForm.Get("grant_type") != "refresh_token" ||
			r.PostForm.Get("refresh_token") != "1//fixture-refresh-a" ||
			r.PostForm.Get("client_id") != "764086051850-colab-fixture.apps.googleusercontent.com" ||
			r.PostForm.Get("client_secret") != "fixture-client-secret" {
			t.Errorf("unexpected form values: %v", r.PostForm)
		}
		return jsonResponse(200, fmt.Sprintf(`{"token_type":"Bearer","access_token":"ya29.issued-%d","expires_in":3600}`, calls.Add(1))), nil
	})

	if err := src.Test(t.Context()); err != nil || src.Status().Cached {
		t.Fatalf("draft test failed: %v cached=%v", err, src.Status().Cached)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			tok, err := src.Token(t.Context())
			if err != nil || tok != "ya29.issued-2" {
				t.Errorf("concurrent mint: tok=%q err=%v", tok, err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 2 || !src.Status().Cached {
		t.Fatalf("expected 2 mints and cached token, calls=%d cached=%v", calls.Load(), src.Status().Cached)
	}
	src.Invalidate("ya29.issued-2")
	if tok, err := src.Token(t.Context()); err != nil || tok != "ya29.issued-3" {
		t.Fatalf("renew after invalidate: tok=%q err=%v", tok, err)
	}
}

func TestRefreshTokenPublicClientAndADCFormat(t *testing.T) {
	adc := `{"type":"authorized_user","client_id":"public-client","refresh_token":"1//adc-refresh","quota_project_id":"demo"}`
	cfg := Config{
		Type:          TypeRefreshToken,
		Secret:        "colab-oauth",
		TokenURL:      googleTokenURL,
		AllowedOrigin: colabAllowedOrigin,
	}
	src, err := Compile(cfg, "json", adc)
	if err != nil {
		t.Fatal(err)
	}
	src.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		if r.PostForm.Has("client_secret") {
			t.Error("public client should omit empty client_secret")
		}
		return jsonResponse(200, `{"token_type":"Bearer","access_token":"ya29.adc","expires_in":600}`), nil
	})
	tok, err := src.Token(t.Context())
	if err != nil || tok != "ya29.adc" {
		t.Fatalf("public client mint failed: tok=%q err=%v", tok, err)
	}
}

func TestRefreshTokenConfigPinningAndValidation(t *testing.T) {
	cfg, secret := refreshFixture(t, "1//fixture-refresh", "sec")
	for _, tc := range []struct {
		name string
		edit func(*Config)
	}{
		{"custom token url", func(c *Config) { c.TokenURL = "https://evil.example/token" }},
		{"http token url", func(c *Config) { c.TokenURL = "http://oauth2.googleapis.com/token" }},
		{"other google origin", func(c *Config) { c.AllowedOrigin = "https://www.googleapis.com" }},
		{"drive origin", func(c *Config) { c.AllowedOrigin = "https://drive.googleapis.com" }},
		{"origin with path", func(c *Config) { c.AllowedOrigin = "https://colab.research.google.com/tun/m" }},
		{"signing field", func(c *Config) { c.Signing.Algorithm = "RS256" }},
		{"lifetime field", func(c *Config) { c.AssertionLifetimeSeconds = 300 }},
		{"claims field", func(c *Config) { c.Claims.Audience = "https://oauth2.googleapis.com/token" }},
	} {
		bad := cfg
		tc.edit(&bad)
		if _, err := Compile(bad, "json", secret); err == nil {
			t.Errorf("%s: invalid config accepted", tc.name)
		}
	}

	if _, err := Waiting(cfg, "pem"); err == nil {
		t.Error("Waiting accepted pem format for oauth2_refresh_token")
	}
	waiting, err := Waiting(cfg, "json")
	if err != nil || waiting.Status().LastError == "" {
		t.Fatalf("Waiting json: err=%v status=%+v", err, waiting.Status())
	}

	// Cross-type secret rejection: RSA signing secret cannot feed refresh exchange,
	// and refresh secret cannot feed JWT bearer exchange.
	jwtCfg, _, rsaSecret := signingFixture(t)
	if _, err := Compile(cfg, "json", rsaSecret); err == nil {
		t.Error("refresh exchange accepted RSA signing secret")
	}
	if _, err := Compile(jwtCfg, "json", secret); err == nil {
		t.Error("JWT bearer exchange accepted refresh secret")
	}

	for _, badSecret := range []string{
		`{"type":"service_account","client_id":"cid","refresh_token":"1//rt"}`,
		`{"refresh_token":"1//rt"}`,
		`{"client_id":"cid","refresh_token":""}`,
		`{"client_id":"cid","refresh_token":"1//has space"}`,
		`{"client_id":"cid","refresh_token":"1//rt","client_secret":123}`,
	} {
		if err := ValidateSecret("json", badSecret); err == nil {
			t.Errorf("ValidateSecret accepted %s", badSecret)
		}
	}
}

func TestRefreshTokenRejectsRedirectAndRotation(t *testing.T) {
	cfg, secret := refreshFixture(t, "1//fixed-refresh", "sec")

	// Redirect must be refused without following.
	redirectSrc, err := Compile(cfg, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	redirectSrc.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusTemporaryRedirect,
			Header:     http.Header{"Location": {"https://evil.example/steal"}},
			Body:       io.NopCloser(bytes.NewReader(nil)),
		}, nil
	})
	if _, err := redirectSrc.Token(t.Context()); err == nil || calls.Load() != 1 {
		t.Fatalf("redirect not refused: err=%v calls=%d", err, calls.Load())
	}

	// Rotated refresh token must be rejected without leaking token values.
	rotSrc, err := Compile(cfg, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	rotSrc.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"token_type":"Bearer","access_token":"ya29.leak-check","expires_in":3600,"refresh_token":"1//rotated-secret"}`), nil
	})
	_, err = rotSrc.Token(t.Context())
	if err == nil || !strings.Contains(err.Error(), "rotated refresh token") {
		t.Fatalf("expected rotated refresh token error, got: %v", err)
	}
	if strings.Contains(err.Error(), "1//rotated-secret") || strings.Contains(err.Error(), "ya29.leak-check") {
		t.Fatalf("error leaked token material: %v", err)
	}

	// Returning the identical refresh token is safe and accepted.
	sameSrc, err := Compile(cfg, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	sameSrc.client.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"token_type":"Bearer","access_token":"ya29.ok","expires_in":3600,"refresh_token":"1//fixed-refresh"}`), nil
	})
	if tok, err := sameSrc.Token(t.Context()); err != nil || tok != "ya29.ok" {
		t.Fatalf("identical refresh token rejected: tok=%q err=%v", tok, err)
	}
}

func TestRefreshTokenUserSwitchChangesGrantAndHealthFingerprint(t *testing.T) {
	cfg, userA := refreshFixture(t, "1//user-a-refresh", "shared-client-secret")
	_, userB := refreshFixture(t, "1//user-b-refresh", "shared-client-secret")
	srcA, err := Compile(cfg, "json", userA)
	if err != nil {
		t.Fatal(err)
	}
	srcB, err := Compile(cfg, "json", userB)
	if err != nil {
		t.Fatal(err)
	}
	if srcA.Fingerprint() == srcB.Fingerprint() {
		t.Fatal("switching Google users with shared client_id kept identical grant fingerprint")
	}
	if srcA.HealthFingerprint() == srcB.HealthFingerprint() {
		t.Fatal("switching Google users with shared client_id kept identical health fingerprint")
	}
}
