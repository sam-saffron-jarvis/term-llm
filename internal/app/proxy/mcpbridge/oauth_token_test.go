package mcpbridge

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testMetadata(authMethod string) Metadata {
	return Metadata{
		Resource:              "https://mcp.example.test/v1/mcp",
		Issuer:                "https://auth.example.test",
		AuthorizationEndpoint: "https://auth.example.test/authorize",
		TokenEndpoint:         "https://auth.example.test/token",
		AuthMethod:            authMethod,
		Scope:                 "mcp:read mcp:write",
		RequireIssuer:         true,
	}
}

func TestAuthorizationURLValidationAndParameters(t *testing.T) {
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789-._~ABC"
	m := testMetadata("client_secret_basic")
	m.AuthorizationEndpoint = "https://auth.example.test/authorize?tenant=alpha"
	callback := "https://bridge.example.test:8443/_proxy/mcp/reg_123/callback"

	raw, err := AuthorizationURL(m, "client-1", callback, "state-xyz", verifier)
	must.NoErr(t, err, "AuthorizationURL failed")
	u, err := url.Parse(raw)
	must.NoErr(t, err, "parse AuthorizationURL")
	if u.Scheme != "https" || u.Host != "auth.example.test" || u.Path != "/authorize" {
		t.Fatalf("unexpected base URL: %s", raw)
	}
	q := u.Query()
	wantParams := map[string]string{
		"tenant":                "alpha",
		"response_type":         "code",
		"client_id":             "client-1",
		"redirect_uri":          callback,
		"state":                 "state-xyz",
		"code_challenge":        oauth2.S256ChallengeFromVerifier(verifier),
		"code_challenge_method": "S256",
		"resource":              m.Resource,
		"scope":                 "mcp:read mcp:write",
	}
	for k, want := range wantParams {
		if got := q.Get(k); got != want {
			t.Errorf("query %q = %q, want %q", k, got, want)
		}
	}

	// Empty scope must be omitted, not sent as empty parameter.
	m.Scope = ""
	rawNoScope, err := AuthorizationURL(m, "client-1", callback, "state-xyz", verifier)
	must.NoErr(t, err, "AuthorizationURL without scope failed")
	uNoScope, _ := url.Parse(rawNoScope)
	if uNoScope.Query().Has("scope") {
		t.Fatalf("expected scope to be omitted, got %q", rawNoScope)
	}

	// Validation rejections.
	badCases := []struct {
		name     string
		mutate   func(*Metadata)
		clientID string
		callback string
		state    string
		verifier string
	}{
		{"short verifier", nil, "c", callback, "s", strings.Repeat("a", 42)},
		{"long verifier", nil, "c", callback, "s", strings.Repeat("a", 129)},
		{"bad verifier char", nil, "c", callback, "s", strings.Repeat("a", 42) + "!"},
		{"http callback", nil, "c", "http://bridge.example.test/cb", "s", verifier},
		{"localhost callback", nil, "c", "https://localhost/cb", "s", verifier},
		{"query in callback", nil, "c", callback + "?x=1", "s", verifier},
		{"non-public auth endpoint", func(m *Metadata) { m.AuthorizationEndpoint = "https://127.0.0.1/authorize" }, "c", callback, "s", verifier},
		{"reserved query in auth endpoint", func(m *Metadata) {
			m.AuthorizationEndpoint = "https://auth.example.test/authorize?resource=https://evil.example.test"
		}, "c", callback, "s", verifier},
		{"missing client_id", nil, "", callback, "s", verifier},
		{"missing state", nil, "c", callback, "", verifier},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			meta := testMetadata("client_secret_basic")
			if tc.mutate != nil {
				tc.mutate(&meta)
			}
			if _, err := AuthorizationURL(meta, tc.clientID, tc.callback, tc.state, tc.verifier); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}
}

func TestExchangeAuthMethodsAndValidation(t *testing.T) {
	const (
		callback = "https://bridge.example.test/_proxy/mcp/reg_1/callback"
		verifier = "0123456789abcdefghijklmnopqrstuvwxyzABCDEFG"
	)

	t.Run("client_secret_basic encodes RFC6749 credentials and omits form creds", func(t *testing.T) {
		creds := Credentials{ClientID: "id+with:special", ClientSecret: "sec/with+chars=1"}
		var calls atomic.Int32
		authMux := http.NewServeMux()
		authMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			authHeader := r.Header.Get("Authorization")
			wantBasic := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(creds.ClientID)+":"+url.QueryEscape(creds.ClientSecret)))
			if authHeader != wantBasic {
				t.Errorf("Authorization = %q, want %q", authHeader, wantBasic)
			}
			must.NoErr(t, r.ParseForm(), "ParseForm")
			if r.PostForm.Has("client_id") || r.PostForm.Has("client_secret") {
				t.Errorf("client_secret_basic must not include client credentials in form body")
			}
			if r.PostForm.Get("grant_type") != "authorization_code" ||
				r.PostForm.Get("code") != "code-1" ||
				r.PostForm.Get("redirect_uri") != callback ||
				r.PostForm.Get("code_verifier") != verifier ||
				r.PostForm.Get("resource") != "https://mcp.example.test/v1/mcp" {
				t.Errorf("unexpected form values: %v", r.PostForm)
			}
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"access_token":  "at-1",
				"token_type":    "bearer",
				"expires_in":    1800,
				"refresh_token": "rt-1",
			})
		})

		client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
		before := time.Now().UTC()
		tok, err := Exchange(context.Background(), client, testMetadata("client_secret_basic"), creds, callback, "code-1", verifier)
		must.NoErr(t, err, "Exchange failed")
		if calls.Load() != 1 {
			t.Fatalf("calls = %d, want 1", calls.Load())
		}
		if tok.AccessToken != "at-1" || tok.RefreshToken != "rt-1" || tok.Scope != "" {
			t.Fatalf("unexpected token: %+v", tok)
		}
		if tok.Expiry.Before(before.Add(1790*time.Second)) || tok.Expiry.After(before.Add(1810*time.Second)) {
			t.Fatalf("unexpected expiry %v relative to %v", tok.Expiry, before)
		}
	})

	t.Run("client_secret_post sends form credentials without Authorization header", func(t *testing.T) {
		creds := Credentials{ClientID: "post-id", ClientSecret: "post-secret"}
		authMux := http.NewServeMux()
		authMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("client_secret_post must not send Authorization header")
			}
			must.NoErr(t, r.ParseForm(), "ParseForm")
			if r.PostForm.Get("client_id") != creds.ClientID || r.PostForm.Get("client_secret") != creds.ClientSecret {
				t.Errorf("unexpected form client creds: %v", r.PostForm)
			}
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"access_token":  "at-post",
				"token_type":    "Bearer",
				"expires_in":    3600,
				"refresh_token": "rt-post",
				"scope":         "read  write read",
			})
		})

		client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
		tok, err := Exchange(context.Background(), client, testMetadata("client_secret_post"), creds, callback, "code-2", verifier)
		must.NoErr(t, err, "Exchange failed")
		if tok.Scope != "read write" {
			t.Fatalf("Scope = %q, want %q", tok.Scope, "read write")
		}
	})

	t.Run("rejects access-only, missing/invalid expires_in, non-bearer, duplicate keys, redirect", func(t *testing.T) {
		cases := []struct {
			name       string
			handler    http.HandlerFunc
			wantSubstr string
		}{
			{
				name: "missing refresh_token",
				handler: func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, map[string]any{
						"access_token": "at", "token_type": "Bearer", "expires_in": 600,
					})
				},
				wantSubstr: "refresh token",
			},
			{
				name: "missing expires_in",
				handler: func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, map[string]any{
						"access_token": "at", "token_type": "Bearer", "refresh_token": "rt",
					})
				},
				wantSubstr: "expires_in",
			},
			{
				name: "zero expires_in",
				handler: func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, map[string]any{
						"access_token": "at", "token_type": "Bearer", "refresh_token": "rt", "expires_in": 0,
					})
				},
				wantSubstr: "expires_in",
			},
			{
				name: "excessive expires_in",
				handler: func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, map[string]any{
						"access_token": "at", "token_type": "Bearer", "refresh_token": "rt", "expires_in": maxTokenLifetimeSeconds + 1,
					})
				},
				wantSubstr: "expires_in",
			},
			{
				name: "non-bearer token_type",
				handler: func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, map[string]any{
						"access_token": "at", "token_type": "DPoP", "refresh_token": "rt", "expires_in": 600,
					})
				},
				wantSubstr: "token_type",
			},
			{
				name: "duplicate JSON keys",
				handler: func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"a","access_token":"b","token_type":"Bearer","refresh_token":"rt","expires_in":600}`))
				},
				wantSubstr: "invalid JSON",
			},
			{
				name: "redirect disallowed",
				handler: func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "https://other.example.test/token", http.StatusTemporaryRedirect)
				},
				wantSubstr: "redirect",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				authMux := http.NewServeMux()
				authMux.HandleFunc("/token", tc.handler)
				client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
				_, err := Exchange(context.Background(), client, testMetadata("client_secret_basic"), Credentials{ClientID: "id", ClientSecret: "sec"}, callback, "code", verifier)
				if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
					t.Fatalf("Exchange err = %v, want substring %q", err, tc.wantSubstr)
				}
			})
		}
	})
}

func TestRefreshPreservationRotationAndErrorClassification(t *testing.T) {
	creds := Credentials{ClientID: "cid", ClientSecret: "super-secret-value"}
	prev := Token{
		AccessToken:  "old-at",
		RefreshToken: "old-rt",
		Scope:        "mcp:read",
		Expiry:       time.Now().Add(-time.Minute),
	}

	t.Run("preserves unrotated refresh token and omitted scope", func(t *testing.T) {
		authMux := http.NewServeMux()
		authMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			must.NoErr(t, r.ParseForm(), "ParseForm")
			if r.PostForm.Get("grant_type") != "refresh_token" ||
				r.PostForm.Get("refresh_token") != "old-rt" ||
				r.PostForm.Get("resource") != "https://mcp.example.test/v1/mcp" {
				t.Errorf("unexpected refresh form: %v", r.PostForm)
			}
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"access_token": "new-at",
				"token_type":   "Bearer",
				"expires_in":   900,
			})
		})
		client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
		got, err := Refresh(context.Background(), client, testMetadata("client_secret_basic"), creds, prev)
		must.NoErr(t, err, "Refresh failed")
		if got.AccessToken != "new-at" || got.RefreshToken != "old-rt" || got.Scope != "mcp:read" {
			t.Fatalf("unexpected refreshed token: %+v", got)
		}
	})

	t.Run("accepts rotated refresh token and updated scope", func(t *testing.T) {
		authMux := http.NewServeMux()
		authMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"access_token":  "new-at-2",
				"token_type":    "Bearer",
				"expires_in":    1200,
				"refresh_token": "rotated-rt",
				"scope":         "mcp:read mcp:write",
			})
		})
		client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
		got, err := Refresh(context.Background(), client, testMetadata("client_secret_post"), creds, prev)
		must.NoErr(t, err, "Refresh failed")
		if got.AccessToken != "new-at-2" || got.RefreshToken != "rotated-rt" || got.Scope != "mcp:read mcp:write" {
			t.Fatalf("unexpected rotated token: %+v", got)
		}
	})

	t.Run("sentinel error classification and no alternative auth probing", func(t *testing.T) {
		cases := []struct {
			name         string
			status       int
			body         string
			wantSentinel error
		}{
			{
				name:         "401 invalid_client",
				status:       http.StatusUnauthorized,
				body:         `{"error":"invalid_client","error_description":"SECRET_TEXT_MUST_NOT_LEAK"}`,
				wantSentinel: ErrInvalidClient,
			},
			{
				name:         "400 invalid_client",
				status:       http.StatusBadRequest,
				body:         `{"error":"invalid_client","error_description":"SECRET_TEXT_MUST_NOT_LEAK"}`,
				wantSentinel: ErrInvalidClient,
			},
			{
				name:         "400 invalid_grant",
				status:       http.StatusBadRequest,
				body:         `{"error":"invalid_grant","error_description":"SECRET_TEXT_MUST_NOT_LEAK"}`,
				wantSentinel: ErrInvalidGrant,
			},
			{
				name:         "401 without JSON error is ambiguous",
				status:       http.StatusUnauthorized,
				body:         `upstream gateway unauthorized SECRET_TEXT_MUST_NOT_LEAK`,
				wantSentinel: nil,
			},
			{
				name:         "400 server_error is ambiguous",
				status:       http.StatusBadRequest,
				body:         `{"error":"server_error","error_description":"SECRET_TEXT_MUST_NOT_LEAK"}`,
				wantSentinel: nil,
			},
			{
				name:         "503 is ambiguous",
				status:       http.StatusServiceUnavailable,
				body:         `{"error":"invalid_grant"}`,
				wantSentinel: nil,
			},
			{
				name:         "400 duplicate error key is ambiguous",
				status:       http.StatusBadRequest,
				body:         `{"error":"invalid_client","error":"invalid_grant"}`,
				wantSentinel: nil,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var calls atomic.Int32
				authMux := http.NewServeMux()
				authMux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(tc.status)
					_, _ = w.Write([]byte(tc.body))
				})
				client := newHermeticHostClient(t, map[string]http.Handler{"auth.example.test": authMux})
				_, err := Refresh(context.Background(), client, testMetadata("client_secret_basic"), creds, prev)
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if calls.Load() != 1 {
					t.Fatalf("token endpoint called %d times, want 1 (must not probe other auth methods)", calls.Load())
				}
				if strings.Contains(err.Error(), "SECRET_TEXT_MUST_NOT_LEAK") || strings.Contains(err.Error(), creds.ClientSecret) {
					t.Fatalf("error leaked untrusted or secret text: %q", err.Error())
				}
				if tc.wantSentinel != nil {
					if !errors.Is(err, tc.wantSentinel) {
						t.Fatalf("errors.Is(%v, %v) = false", err, tc.wantSentinel)
					}
				} else {
					if errors.Is(err, ErrInvalidClient) || errors.Is(err, ErrInvalidGrant) {
						t.Fatalf("ambiguous error %v must not match ErrInvalidClient or ErrInvalidGrant", err)
					}
				}
			})
		}
	})
}
