package exchange

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func signingFixture(t *testing.T) (Config, *rsa.PrivateKey, string) {
	t.Helper()
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(k)
	if err != nil {
		t.Fatal(err)
	}
	p := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	data, err := json.Marshal(map[string]string{"signer": string(p), "issuer": "test-app", "kid": "test-id", "unrelated": "not-projectable"})
	if err != nil {
		t.Fatal(err)
	}
	return Config{Type: "oauth2_jwt_bearer", Secret: "key", TokenURL: "https://issuer.example/token", AllowedOrigin: "https://api.example", Signing: Signing{Algorithm: "RS256", KeyField: "signer", Kid: &Field{Field: "kid"}}, Claims: Claims{IssuerField: "issuer", Audience: "https://aud.example", Subject: "tester", Scope: "reports.read"}}, k, string(data)
}

func validateAssertion(k *rsa.PrivateKey, jwt string) error {
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		return fmt.Errorf("not a JWT")
	}
	var decoded [3][]byte
	for i, p := range parts {
		data, err := base64.RawURLEncoding.DecodeString(p)
		if err != nil {
			return err
		}
		decoded[i] = data
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, h[:], decoded[2]); err != nil {
		return err
	}
	var header map[string]string
	var claims struct {
		Iss, Aud, Sub, Scope string
		Iat, Exp             int64
	}
	if json.Unmarshal(decoded[0], &header) != nil || header["kid"] != "test-id" || header["alg"] != "RS256" {
		return fmt.Errorf("unexpected JOSE header")
	}
	if json.Unmarshal(decoded[1], &claims) != nil || claims.Iss != "test-app" || claims.Sub != "tester" || claims.Scope != "reports.read" || claims.Aud != "https://aud.example" || claims.Exp-claims.Iat != 300 {
		return fmt.Errorf("unexpected signed claims")
	}
	return nil
}
func TestJWTBearerRoundTrip(t *testing.T) {
	c, key, secret := signingFixture(t)
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.PostFormValue("grant_type") != grant || len(r.PostForm) != 2 {
			t.Error("wrong token request")
		}
		if err := validateAssertion(key, r.PostFormValue("assertion")); err != nil {
			t.Error(err)
		}
		fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"issued-%d","expires_in":3600}`, calls.Add(1))
	}))
	defer server.Close()
	c.TokenURL = server.URL
	s, err := Compile(c, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	s.client.Transport = server.Client().Transport
	if err := s.Test(t.Context()); err != nil || s.Status().Cached {
		t.Fatalf("draft test: %v", err)
	}
	var wg sync.WaitGroup
	for range 12 {
		wg.Go(func() {
			v, err := s.Token(t.Context())
			if err != nil || v != "issued-2" {
				t.Errorf("concurrent mint failed: %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 2 || !s.Status().Cached {
		t.Fatal("token not reused")
	}
	s.Invalidate("issued-1")
	if !s.Status().Cached {
		t.Fatal("stale 401 invalidated newer token")
	}
	s.Invalidate("issued-2")
	if v, err := s.Token(t.Context()); err != nil || v != "issued-3" {
		t.Fatalf("renew: %v", err)
	}
}
func TestExchangeRefusesRedirectAndPreservesSafeErrors(t *testing.T) {
	c, _, secret := signingFixture(t)
	c.Scope, c.Claims.Scope = c.Claims.Scope, ""
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.PostFormValue("scope") != "reports.read" {
			t.Error("missing form scope")
		}
		calls.Add(1)
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/forbidden", 307)
			return
		}
		w.WriteHeader(400)
		fmt.Fprint(w, `{"error":"invalid_grant","error_description":"do-not-print"}`)
	}))
	defer server.Close()
	for _, p := range []string{"/redirect", "/reject"} {
		c.TokenURL = server.URL + p
		s, err := Compile(c, "json", secret)
		if err != nil {
			t.Fatal(err)
		}
		s.client.Transport = server.Client().Transport
		for range 2 {
			if _, err = s.Token(t.Context()); err == nil || strings.Contains(err.Error(), "do-not-print") {
				t.Fatal("unsafe or missing error")
			}
		}
		if s.Status().Cached || s.Status().LastError == "" {
			t.Fatal("wrong failure state")
		}
	}
	if calls.Load() != 2 {
		t.Fatal("redirect followed or missing backoff")
	}
}
func TestSigningFieldBoundaries(t *testing.T) {
	c, _, secret := signingFixture(t)
	keys, metadata := Fields("json", secret)
	if !slices.Equal(keys, []string{"signer"}) || !slices.Equal(metadata, []string{"issuer", "kid"}) {
		t.Fatal("unexpected secret metadata")
	}
	for _, edit := range []func(*Config){func(c *Config) { c.TokenURL = "http://example.org" }, func(c *Config) { c.TokenURL = "https://user:pass@example.org/token" }, func(c *Config) { c.AllowedOrigin += "/path" }, func(c *Config) { c.Claims.IssuerField = "signer" }, func(c *Config) { c.Signing.Kid = &Field{Field: "signer"} }, func(c *Config) { c.Signing.Algorithm = "none" }, func(c *Config) { c.Scope = "duplicate" }} {
		bad := c
		edit(&bad)
		if _, err := Compile(bad, "json", secret); err == nil {
			t.Error("invalid exchange accepted")
		}
	}
	s, err := Compile(c, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := s.Token(ctx); err == nil {
		t.Fatal("ignored canceled caller")
	}
}
func TestTokenResponseValidation(t *testing.T) {
	start := time.Now()
	v, err := parseToken([]byte(`{"token_type":"bearer","access_token":"demo"}`), start, "")
	if err != nil || v.expiry.Sub(start) != 5*time.Minute {
		t.Fatal("expected bounded fallback lifetime")
	}
	for _, body := range []string{`{}`, `{"token_type":"Basic","access_token":"demo"}`, `{"token_type":"Bearer","access_token":"demo\nheader"}`, `{"token_type":"Bearer","access_token":"demo","expires_in":0}`} {
		if _, err := parseToken([]byte(body), start, ""); err == nil {
			t.Error("invalid token response accepted")
		}
	}
}

func TestRepeatedRejectionsLimitMintRate(t *testing.T) {
	c, _, secret := signingFixture(t)
	var calls atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"token-%d","expires_in":300}`, calls.Add(1))
	}))
	defer server.Close()
	c.TokenURL = server.URL
	s, err := Compile(c, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	s.client.Transport = server.Client().Transport
	for range 2 {
		v, err := s.Token(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		s.Invalidate(v)
	}
	if v, err := s.Token(t.Context()); err == nil || v != "" || calls.Load() != 2 {
		t.Fatal("repeated upstream 401 initiated another mint or reused a rejected token")
	}
}

func TestEarlyRefreshFailureUsesUnexpiredTokenOnly(t *testing.T) {
	c, _, secret := signingFixture(t)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer server.Close()
	c.TokenURL = server.URL
	s, err := Compile(c, "json", secret)
	if err != nil {
		t.Fatal(err)
	}
	s.client.Transport = server.Client().Transport
	s.cached = token{value: "old", refresh: time.Now().Add(-time.Second), expiry: time.Now().Add(time.Minute)}
	if v, err := s.Token(t.Context()); err != nil || v != "old" || s.Status().LastError == "" {
		t.Fatal("lost still-valid token or refresh diagnostic")
	}
	s.cached.expiry = time.Now().Add(-time.Second)
	if v, err := s.Token(t.Context()); err == nil || v != "" || s.Status().Cached {
		t.Fatal("returned expired token during backoff")
	}
}
