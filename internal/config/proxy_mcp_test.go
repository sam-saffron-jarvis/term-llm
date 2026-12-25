package config

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"gopkg.in/yaml.v3"
)

func TestProxyMCPServersSelectionAndRuntimeBinding(t *testing.T) {
	payload := proxyDiscoveryPayload{
		Providers: []proxyDiscoveredProvider{
			familyProvider("chatgpt", "inference", familyRoute("chatgpt", "chatgpt", "/chatgpt/")),
		},
		MCPServers: []proxyprofile.MCPDiscoveryServer{
			{ID: "library", Host: "bridge.example.com"},
			{ID: "docs"},
		},
	}
	tests := []struct {
		name       string
		proxyExtra string
		wantMCP    []string
		wantInf    bool
	}{
		{name: "proxy-all", wantMCP: []string{"docs", "library"}, wantInf: true},
		{name: "direct exclusion", proxyExtra: "  direct: [docs]\n", wantMCP: []string{"library"}, wantInf: true},
		{name: "mcp-only allowlist", proxyExtra: "  providers: [library]\n", wantMCP: []string{"library"}},
		{name: "allowlist with inference", proxyExtra: "  providers: [chatgpt, library]\n", wantMCP: []string{"library"}, wantInf: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, root := loadFamilyProxy(t, payload, tc.proxyExtra, "")
			servers := cfg.ProxyMCPServers()
			if len(servers) != len(tc.wantMCP) {
				t.Fatalf("servers = %+v, want %v", servers, tc.wantMCP)
			}
			for _, id := range tc.wantMCP {
				got, ok := servers[id]
				if !ok {
					t.Fatalf("missing MCP server %q in %+v", id, servers)
				}
				want := ProxyMCPServer{URL: root + "/mcp/" + id + "/", Token: familyProxyToken}
				if id == "library" {
					want.Host = "bridge.example.com" // loopback http root keeps dial URL
				}
				if got != want {
					t.Errorf("server %q = %+v, want %+v", id, got, want)
				}
			}
			if got := cfg.Providers["chatgpt"].ProxyBinding != ""; got != tc.wantInf {
				t.Errorf("inference proxied = %v, want %v (%+v)", got, tc.wantInf, cfg.Providers["chatgpt"])
			}
			if !tc.wantInf {
				if _, ok := proxyclient.Lookup(unavailableProxyEndpoint(root, "chatgpt")); ok {
					t.Error("MCP-only selection registered a chatgpt proxy binding")
				}
				if p := cfg.Providers["chatgpt"]; p.ProxyBinding != "" {
					t.Errorf("MCP-only selection proxied chatgpt: %+v", p)
				}
				for name, p := range cfg.Providers {
					if p.ProxyBinding != "" {
						t.Errorf("MCP-only selection proxied provider %s: %+v", name, p)
					}
				}
				if err := Save(cfg); err == nil || !strings.Contains(err.Error(), "materialized proxy") {
					t.Errorf("MCP-only materialized config should not be saved: %v", err)
				}
			}
			// Runtime bindings are copies and never serialized.
			servers["mutated"] = ProxyMCPServer{URL: "https://evil.example.test"}
			if _, ok := cfg.ProxyMCPServers()["mutated"]; ok {
				t.Fatal("ProxyMCPServers exposed internal map")
			}
			for _, raw := range []any{cfg.ProxyMCPServers()["library"], cfg.Proxy, cfg} {
				data, err := json.Marshal(raw)
				must.NoErr(t, err)
				for _, secret := range []string{"/mcp/library/", "bridge.example.com", "mcpServers", "mcp_servers"} {
					if strings.Contains(string(data), secret) {
						t.Errorf("serialized %T leaked %q: %s", raw, secret, data)
					}
				}
				if _, ok := raw.(ProxyMCPServer); ok && strings.Contains(string(data), familyProxyToken) {
					t.Errorf("serialized ProxyMCPServer leaked token: %s", data)
				}
			}
			if data, err := yaml.Marshal(cfg.ProxyMCPServers()["library"]); err != nil || len(data) > 3 {
				t.Errorf("ProxyMCPServer serialized to YAML: %q, %v", data, err)
			}
		})
	}
}

func TestProxyMCPHostOnlyForLoopbackHTTPRoots(t *testing.T) {
	payload := proxyDiscoveryPayload{MCPServers: []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "bridge.example.com"}}}
	cat, err := validateDiscoveryPayload(payload)
	must.NoErr(t, err)
	for _, tc := range []struct{ root, wantHost string }{
		{"http://127.0.0.1:9080", "bridge.example.com"},
		{"http://localhost:9080", "bridge.example.com"},
		{"http://[::1]:9080", "bridge.example.com"},
		{"https://127.0.0.1:9080", ""},
		{"https://bridge.example.com", ""},
		{"https://bridge.example.com/prefix", ""},
	} {
		stubProxyDiscovery(t, func(_, _ string) (*proxyDiscoveryCatalog, error) { return cat, nil })
		cfg := Config{Proxy: ProxyConfig{URL: tc.root, Token: familyProxyToken}}
		if err := cfg.materializeProxy(nil); err != nil {
			t.Fatalf("%s: %v", tc.root, err)
		}
		got := cfg.ProxyMCPServers()["library"]
		if got.URL != tc.root+"/mcp/library/" || got.Host != tc.wantHost || got.Token != familyProxyToken {
			t.Errorf("%s: server = %+v, want host %q", tc.root, got, tc.wantHost)
		}
	}
}

func TestProxyMCPDiscoveryValidatesMalformedMetadata(t *testing.T) {
	for _, tc := range []struct {
		name    string
		servers []proxyprofile.MCPDiscoveryServer
	}{
		{"invalid id", []proxyprofile.MCPDiscoveryServer{{ID: "../bad"}}},
		{"duplicate id", []proxyprofile.MCPDiscoveryServer{{ID: "library"}, {ID: "library"}}},
		{"provider collision", []proxyprofile.MCPDiscoveryServer{{ID: "chatgpt"}}},
		{"route collision", []proxyprofile.MCPDiscoveryServer{{ID: "chatgpt-route"}}},
		{"host with scheme", []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "https://bridge.example.com"}}},
		{"host with credentials", []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "user@bridge.example.com"}}},
		{"host with path", []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "bridge.example.com/path"}}},
		{"host loopback", []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "127.0.0.1:8443"}}},
		{"host localhost", []proxyprofile.MCPDiscoveryServer{{ID: "library", Host: "localhost:8443"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := proxyDiscoveryPayload{
				Providers:  []proxyDiscoveredProvider{familyProvider("chatgpt", "inference", familyRoute("chatgpt-route", "chatgpt", "/chatgpt/"))},
				MCPServers: tc.servers,
			}
			if _, err := validateDiscoveryPayload(payload); err == nil {
				t.Fatalf("malformed MCP discovery was accepted: %+v", tc.servers)
			}
		})
	}
	// A public authority is stored; absent host metadata stays empty.
	cat, err := validateDiscoveryPayload(proxyDiscoveryPayload{MCPServers: []proxyprofile.MCPDiscoveryServer{
		{ID: "library", Host: "bridge.example.com:8443"},
		{ID: "docs"},
	}})
	must.NoErr(t, err)
	if cat.MCPServers["library"].Host != "bridge.example.com:8443" || cat.MCPServers["docs"].Host != "" {
		t.Fatalf("unexpected normalized MCP hosts: %+v", cat.MCPServers)
	}
}

func TestProxyMCPSelectionRejectsUnavailableIDs(t *testing.T) {
	payload := proxyDiscoveryPayload{MCPServers: []proxyprofile.MCPDiscoveryServer{{ID: "library"}}}
	for _, tc := range []struct{ extra, want string }{
		{"  providers: [missing]\n", "not a known provider"},
		{"  direct: [missing]\n", "unique known integration names"},
	} {
		t.Run(tc.extra, func(t *testing.T) {
			resetProxyDiscoveryCache()
			t.Cleanup(resetProxyDiscoveryCache)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_ = json.NewEncoder(w).Encode(payload)
			}))
			defer srv.Close()
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			writeTestConfig(t, home, "proxy:\n  url: "+srv.URL+"\n  token: "+familyProxyToken+"\n"+tc.extra)
			if _, err := LoadWithoutCredentials(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q error, got %v", tc.want, err)
			}
		})
	}
}

func TestProxyMCPDiscoverySendsCapabilityAndTagsToken(t *testing.T) {
	resetProxyDiscoveryCache()
	t.Cleanup(resetProxyDiscoveryCache)
	secret := "sk-tlp-" + strings.Repeat("c", 64)
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get(proxyprofile.ClassificationDiscoveryHeader)
		if r.Header.Get("Authorization") != "Bearer "+secret+".laptop" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(proxyDiscoveryPayload{MCPServers: []proxyprofile.MCPDiscoveryServer{{ID: "library"}}})
	}))
	defer srv.Close()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeTestConfig(t, home, "proxy:\n  url: "+srv.URL+"\n  token: "+secret+"\n  tag: laptop\n  providers: [library]\n")
	cfg, err := LoadWithoutCredentials()
	must.NoErr(t, err)
	got := cfg.ProxyMCPServers()
	want := map[string]ProxyMCPServer{"library": {URL: srv.URL + "/mcp/library/", Token: secret + ".laptop"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("ProxyMCPServers = %+v, want %+v", got, want)
	}
	tokens := strings.Split(gotHeader, ",")
	for i := range tokens {
		tokens[i] = strings.TrimSpace(tokens[i])
	}
	if !slices.Contains(tokens, proxyprofile.MCPDiscoveryCapability) {
		t.Fatalf("capability header %q missing %q", gotHeader, proxyprofile.MCPDiscoveryCapability)
	}
}

func TestProxyMCPSelectionBuiltinAndMissingMount(t *testing.T) {
	payload := proxyDiscoveryPayload{MCPServers: []proxyprofile.MCPDiscoveryServer{{ID: "openai"}}}
	for _, tc := range []struct {
		selection string
		want      bool
	}{
		{"providers: [openai]", true},
		{"providers: [mcp:openai, mcp:paused]", true},
		{"providers: [mcp:paused]", false},
		{"direct: [mcp:paused]", true},
		{"direct: [mcp:openai]", false},
	} {
		t.Run(tc.selection, func(t *testing.T) {
			cfg, _ := loadFamilyProxy(t, payload, "  "+tc.selection+"\n", "")
			servers := cfg.ProxyMCPServers()
			if _, got := servers["openai"]; got != tc.want || servers["paused"].URL != "" {
				t.Fatalf("unexpected MCP selection for %s", tc.selection)
			}
			if strings.HasPrefix(tc.selection, "providers: [mcp:") && cfg.Providers["openai"].ProxyBinding != "" {
				t.Fatal("MCP-only selection changed inference routing")
			}
		})
	}
}
