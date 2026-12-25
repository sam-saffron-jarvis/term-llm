package mcpbridge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

type oauthTestRoundTripper func(*http.Request) (*http.Response, error)

func (f oauthTestRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

// newHermeticHostClient routes public HTTPS test hostnames to local in-process
// handlers without touching the network or DNS.
func newHermeticHostClient(t *testing.T, hosts map[string]http.Handler) *http.Client {
	t.Helper()
	servers := make(map[string]*httptest.Server, len(hosts))
	for host, handler := range hosts {
		srv := httptest.NewServer(handler)
		t.Cleanup(srv.Close)
		servers[host] = srv
	}
	return &http.Client{
		Transport: oauthTestRoundTripper(func(req *http.Request) (*http.Response, error) {
			srv, ok := servers[req.URL.Host]
			if !ok {
				t.Errorf("unexpected host requested: %s", req.URL.String())
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}
			forwarded := req.Clone(req.Context())
			forwarded.RequestURI = ""
			forwarded.Host = req.URL.Host
			targetURL := *req.URL
			targetURL.Scheme = "http"
			targetURL.Host = strings.TrimPrefix(srv.URL, "http://")
			forwarded.URL = &targetURL
			return srv.Client().Transport.RoundTrip(forwarded)
		}),
	}
}

func writeOAuthTestJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func TestDiscoverChallengePRMAndCrossOriginIssuer(t *testing.T) {
	const (
		resource = "https://mcp.example.test/api/v1/mcp"
		issuer   = "https://auth.example.test/tenants/acme"
	)

	var seenAuthHeader atomic.Bool
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/api/v1/mcp", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			seenAuthHeader.Store(true)
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="https://mcp.example.test/meta/prm.json", scope="tools:read  tools:write tools:read"`)
		w.WriteHeader(http.StatusUnauthorized)
	})
	mcpMux.HandleFunc("/meta/prm.json", func(w http.ResponseWriter, r *http.Request) {
		writeOAuthTestJSON(w, http.StatusOK, map[string]any{
			"resource":                 resource,
			"authorization_servers":    []string{issuer},
			"scopes_supported":         []string{"fallback:scope"},
			"bearer_methods_supported": []string{"header"},
		})
	})

	authMux := http.NewServeMux()
	authMux.HandleFunc("/.well-known/oauth-authorization-server/tenants/acme", func(w http.ResponseWriter, r *http.Request) {
		writeOAuthTestJSON(w, http.StatusOK, map[string]any{
			"issuer":                                         issuer,
			"authorization_endpoint":                         issuer + "/authorize?prompt=consent",
			"token_endpoint":                                 issuer + "/token",
			"response_types_supported":                       []string{"code"},
			"grant_types_supported":                          []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":               []string{"S256"},
			"token_endpoint_auth_methods_supported":          []string{"client_secret_post", "client_secret_basic"},
			"scopes_supported":                               []string{"as:admin", "as:everything"},
			"authorization_response_iss_parameter_supported": true,
		})
	})

	client := newHermeticHostClient(t, map[string]http.Handler{
		"mcp.example.test":  mcpMux,
		"auth.example.test": authMux,
	})

	got, err := Discover(context.Background(), client, resource)
	must.NoErr(t, err, "Discover failed")
	if seenAuthHeader.Load() {
		t.Fatal("Discover must not send credentials")
	}

	want := Metadata{
		Resource:              resource,
		Issuer:                issuer,
		AuthorizationEndpoint: issuer + "/authorize?prompt=consent",
		TokenEndpoint:         issuer + "/token",
		AuthMethod:            "client_secret_basic",
		Scope:                 "tools:read tools:write",
		RequireIssuer:         true,
	}
	if got != want {
		t.Fatalf("Discover() = %+v, want %+v", got, want)
	}
}

func TestDiscoverWellKnownFallbackAndOIDCVariants(t *testing.T) {
	tests := []struct {
		name         string
		resource     string
		prmPath      string
		issuer       string
		asMetaPath   string
		authMethods  []string
		wantMethod   string
		prmScopes    []string
		wantScope    string
		unauthStatus int
	}{
		{
			name:         "path-inserted PRM and default basic auth with OIDC discovery",
			resource:     "https://mcp.example.test/v2/stream",
			prmPath:      "/.well-known/oauth-protected-resource/v2/stream",
			issuer:       "https://auth.example.test",
			asMetaPath:   "/.well-known/openid-configuration",
			authMethods:  nil, // RFC 8414 default is client_secret_basic
			wantMethod:   "client_secret_basic",
			prmScopes:    []string{"mcp:read", "mcp:write"},
			wantScope:    "mcp:read mcp:write",
			unauthStatus: http.StatusUnauthorized,
		},
		{
			name:         "root PRM with exact resource and path-appended OIDC with client_secret_post",
			resource:     "https://mcp.example.test/v2/stream",
			prmPath:      "/.well-known/oauth-protected-resource",
			issuer:       "https://auth.example.test/org/1",
			asMetaPath:   "/org/1/.well-known/openid-configuration",
			authMethods:  []string{"none", "client_secret_post"},
			wantMethod:   "client_secret_post",
			prmScopes:    nil, // must not pull AS scopes_supported
			wantScope:    "",
			unauthStatus: http.StatusOK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			mcpMux := http.NewServeMux()
			mcpMux.HandleFunc("/v2/stream", func(w http.ResponseWriter, r *http.Request) {
				if tc.unauthStatus == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", "Bearer")
				}
				w.WriteHeader(tc.unauthStatus)
			})
			mcpMux.HandleFunc(tc.prmPath, func(w http.ResponseWriter, r *http.Request) {
				body := map[string]any{
					"resource":              tc.resource,
					"authorization_servers": []string{tc.issuer},
				}
				if len(tc.prmScopes) > 0 {
					body["scopes_supported"] = tc.prmScopes
				}
				writeOAuthTestJSON(w, http.StatusOK, body)
			})

			authMux := http.NewServeMux()
			authMux.HandleFunc(tc.asMetaPath, func(w http.ResponseWriter, r *http.Request) {
				body := map[string]any{
					"issuer":                           tc.issuer,
					"authorization_endpoint":           tc.issuer + "/oauth/authorize",
					"token_endpoint":                   tc.issuer + "/oauth/token",
					"response_types_supported":         []string{"code"},
					"code_challenge_methods_supported": []string{"S256"},
					"scopes_supported":                 []string{"as:should_not_be_requested"},
				}
				if tc.authMethods != nil {
					body["token_endpoint_auth_methods_supported"] = tc.authMethods
				}
				writeOAuthTestJSON(w, http.StatusOK, body)
			})

			client := newHermeticHostClient(t, map[string]http.Handler{
				"mcp.example.test":  mcpMux,
				"auth.example.test": authMux,
			})

			got, err := Discover(context.Background(), client, tc.resource)
			must.NoErr(t, err, "Discover failed")
			if got.AuthMethod != tc.wantMethod {
				t.Fatalf("AuthMethod = %q, want %q", got.AuthMethod, tc.wantMethod)
			}
			if got.Scope != tc.wantScope {
				t.Fatalf("Scope = %q, want %q", got.Scope, tc.wantScope)
			}
			if got.RequireIssuer {
				t.Fatalf("RequireIssuer = true, want false")
			}
		})
	}
}

func TestDiscoverRejectsInvalidURLsAndProtocolFailures(t *testing.T) {
	const (
		resource = "https://mcp.example.test/mcp"
		issuer   = "https://auth.example.test"
	)

	t.Run("invalid resource URLs", func(t *testing.T) {
		client := &http.Client{Transport: oauthTestRoundTripper(func(*http.Request) (*http.Response, error) {
			t.Fatal("network must not be contacted for invalid resource URL")
			return nil, nil
		})}
		for _, bad := range []string{
			"",
			"http://mcp.example.test/mcp",
			"https://localhost/mcp",
			"https://sub.localhost/mcp",
			"https://127.0.0.1/mcp",
			"https://10.0.0.1/mcp",
			"https://203.0.113.1/mcp",
			"https://mcp.example.test:8443/mcp",
			"https://user@mcp.example.test/mcp",
			"https://mcp.example.test/mcp?foo=bar",
			"https://mcp.example.test/mcp#frag",
			"https://mcp.example.test/mcp\n",
		} {
			if _, err := Discover(context.Background(), client, bad); err == nil {
				t.Errorf("Discover(%q) succeeded, want error", bad)
			}
		}
	})

	basePRM := func() map[string]any {
		return map[string]any{
			"resource":              resource,
			"authorization_servers": []string{issuer},
		}
	}
	baseASM := func() map[string]any {
		return map[string]any{
			"issuer":                                issuer,
			"authorization_endpoint":                issuer + "/authorize",
			"token_endpoint":                        issuer + "/token",
			"response_types_supported":              []string{"code"},
			"grant_types_supported":                 []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":      []string{"S256"},
			"token_endpoint_auth_methods_supported": []string{"client_secret_basic"},
		}
	}

	cases := []struct {
		name       string
		mcpSetup   func(*http.ServeMux)
		authSetup  func(*http.ServeMux)
		wantSubstr string
	}{
		{
			name: "redirect on resource endpoint",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, "https://other.example.test/mcp", http.StatusFound)
				})
			},
			wantSubstr: "redirect",
		},
		{
			name: "non-public resource_metadata in WWW-Authenticate",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="http://127.0.0.1/prm.json"`)
					w.WriteHeader(http.StatusUnauthorized)
				})
			},
			wantSubstr: "public HTTPS",
		},
		{
			name: "missing protected resource metadata",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) {
					w.WriteHeader(http.StatusUnauthorized)
				})
			},
			wantSubstr: "RFC 9728",
		},
		{
			name: "PRM resource mismatch",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					prm := basePRM()
					prm["resource"] = "https://mcp.example.test"
					writeOAuthTestJSON(w, http.StatusOK, prm)
				})
			},
			wantSubstr: "does not match MCP endpoint",
		},
		{
			name: "PRM missing authorization servers",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					prm := basePRM()
					prm["authorization_servers"] = []string{}
					writeOAuthTestJSON(w, http.StatusOK, prm)
				})
			},
			wantSubstr: "does not specify an authorization server",
		},
		{
			name: "PRM multiple ambiguous authorization servers",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					prm := basePRM()
					prm["authorization_servers"] = []string{issuer, "https://other-auth.example.test"}
					writeOAuthTestJSON(w, http.StatusOK, prm)
				})
			},
			wantSubstr: "single authorization server",
		},
		{
			name: "PRM bearer methods exclude header",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					prm := basePRM()
					prm["bearer_methods_supported"] = []string{"body"}
					writeOAuthTestJSON(w, http.StatusOK, prm)
				})
			},
			wantSubstr: "bearer",
		},
		{
			name: "AS metadata missing (no legacy fallback)",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			wantSubstr: "does not publish OAuth or OpenID Connect metadata",
		},
		{
			name: "AS metadata redirect rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					http.Redirect(w, r, issuer+"/other", http.StatusFound)
				})
			},
			wantSubstr: "redirect",
		},
		{
			name: "AS issuer trailing-slash mismatch rejected (exact match)",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["issuer"] = issuer + "/"
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "issuer does not match",
		},
		{
			name: "AS authorization_endpoint non-public browser destination rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["authorization_endpoint"] = "javascript:alert(1)"
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "public HTTPS",
		},
		{
			name: "AS authorization_endpoint pre-populated OAuth query param rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["authorization_endpoint"] = issuer + "/authorize?redirect_uri=https://evil.example.test/cb"
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "pre-populate",
		},
		{
			name: "AS missing PKCE S256 (plain only)",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["code_challenge_methods_supported"] = []string{"plain"}
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "PKCE S256",
		},
		{
			name: "AS public-only client auth method rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["token_endpoint_auth_methods_supported"] = []string{"none"}
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "confidential client authentication",
		},
		{
			name: "AS explicit grant_types without refresh_token rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					asm := baseASM()
					asm["grant_types_supported"] = []string{"authorization_code"}
					writeOAuthTestJSON(w, http.StatusOK, asm)
				})
			},
			wantSubstr: "refresh_token",
		},
		{
			name: "AS duplicate JSON keys rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"issuer":"https://auth.example.test","issuer":"https://evil.example.test"}`))
				})
			},
			wantSubstr: "invalid authorization server metadata JSON",
		},
		{
			name: "AS oversized metadata rejected",
			mcpSetup: func(m *http.ServeMux) {
				m.HandleFunc("/mcp", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
				m.HandleFunc("/.well-known/oauth-protected-resource", func(w http.ResponseWriter, r *http.Request) {
					writeOAuthTestJSON(w, http.StatusOK, basePRM())
				})
			},
			authSetup: func(m *http.ServeMux) {
				m.HandleFunc("/.well-known/oauth-authorization-server", func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"pad":"` + strings.Repeat("a", maxMetadataBodyBytes+10) + `"}`))
				})
			},
			wantSubstr: "maximum size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mcpMux := http.NewServeMux()
			if tc.mcpSetup != nil {
				tc.mcpSetup(mcpMux)
			}
			authMux := http.NewServeMux()
			if tc.authSetup != nil {
				tc.authSetup(authMux)
			}
			client := newHermeticHostClient(t, map[string]http.Handler{
				"mcp.example.test":  mcpMux,
				"auth.example.test": authMux,
			})
			_, err := Discover(context.Background(), client, resource)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
		})
	}
}
