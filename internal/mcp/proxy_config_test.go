package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/config"
	mcpoauth "github.com/term-llm/term-llm/internal/mcp/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAddProxyServersNaturalNamesFallbacksAndValidation(t *testing.T) {
	longID := strings.Repeat("x", 80)
	defs := map[string]config.ProxyMCPServer{
		"hubspot":           {URL: "https://hubspot.example/mcp", Token: "hubspot-token", Host: "hubspot.example"},
		"library":           {URL: "https://library.example/mcp", Token: "library-token"},
		"proxy-library":     {URL: "https://proxy-library.example/mcp", Token: "proxy-library-token"},
		"bad id/with:chars": {URL: "https://bad.example/mcp", Token: "bad-token"},
		longID:              {URL: "https://long.example/mcp", Token: "long-token"},
		"webmcp":            {URL: "https://webmcp.example/mcp", Token: "webmcp-token"},
	}
	cfg := &Config{Servers: map[string]ServerConfig{
		"library": {Command: "local-library"},
	}}
	cfg.AddProxyServers(defs)

	longName := "proxy-" + strings.Repeat("x", 58)
	want := map[string]string{
		"hubspot":                 "hubspot",
		"proxy-library-2":         "library",
		"proxy-library":           "proxy-library",
		"proxy-bad-id-with-chars": "bad id/with:chars",
		longName:                  longID,
		"proxy-webmcp":            "webmcp",
	}
	if len(cfg.Servers) != len(want)+1 {
		t.Fatalf("servers = %v", cfg.ServerNames())
	}
	for name, source := range want {
		server, ok := cfg.Servers[name]
		if !ok {
			t.Fatalf("missing generated server %q in %v", name, cfg.ServerNames())
		}
		if !server.IsProxy() {
			t.Errorf("%s IsProxy() = false", name)
		}
		if server.proxy == nil || server.proxy.source != source {
			t.Errorf("%s source = %#v, want %q", name, server.proxy, source)
		}
		if server.Type != "http" || server.URL != defs[source].URL {
			t.Errorf("%s type/url = %q/%q", name, server.Type, server.URL)
		}
		if server.proxy.endpoint != defs[source].URL || server.proxy.token != defs[source].Token || server.proxy.host != defs[source].Host {
			t.Errorf("%s binding = %#v, want %#v", name, server.proxy, defs[source])
		}
		if err := ValidateServerName(name); err != nil {
			t.Errorf("%s invalid: %v", name, err)
		}
		if len(name) > maxMCPServerNameLen {
			t.Errorf("%s length %d exceeds %d", name, len(name), maxMCPServerNameLen)
		}
	}
	local := cfg.Servers["library"]
	if local.IsProxy() || local.Command != "local-library" {
		t.Fatalf("local server was overwritten: %#v", local)
	}
}

func TestAddProxyServersProtectsOtherNaturalIDs(t *testing.T) {
	cfg := &Config{Servers: map[string]ServerConfig{
		"foo": {Command: "local-foo"},
	}}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"foo":       {URL: "https://foo.example/mcp", Token: "foo-token"},
		"proxy-foo": {URL: "https://proxy-foo.example/mcp", Token: "proxy-foo-token"},
		"foo__bar":  {URL: "https://foo.example/mcp/foo__bar/"},
		"a b":       {URL: "https://a-b.example/mcp", Token: "a-b-token"},
		"proxy-a-b": {URL: "https://proxy-a-b.example/mcp", Token: "proxy-a-b-token"},
	})
	wantSources := map[string]string{
		"foo":           "",
		"proxy-foo-2":   "foo",
		"proxy-foo":     "proxy-foo",
		"proxy-foo-bar": "foo__bar",
		"proxy-a-b-2":   "a b",
		"proxy-a-b":     "proxy-a-b",
	}
	for name, source := range wantSources {
		server, ok := cfg.Servers[name]
		if !ok {
			t.Fatalf("missing %q in %v", name, cfg.ServerNames())
		}
		if source == "" {
			if server.IsProxy() {
				t.Fatalf("local %q replaced by proxy", name)
			}
			continue
		}
		if !server.IsProxy() || server.proxy.source != source {
			t.Fatalf("%s = %#v, want source %q", name, server.proxy, source)
		}
	}
}

func TestAddProxyServersDeterministicAcrossInsertionOrders(t *testing.T) {
	ids := []string{"library", "proxy-library", "hubspot", "a b", "proxy-a-b", strings.Repeat("y", 70)}
	build := func(ordered []string) map[string]ServerConfig {
		cfg := &Config{Servers: map[string]ServerConfig{"library": {Command: "local"}}}
		defs := make(map[string]config.ProxyMCPServer, len(ids))
		for _, id := range ordered {
			defs[id] = config.ProxyMCPServer{URL: "https://" + strings.ReplaceAll(strings.TrimSpace(id), " ", "-") + ".example/mcp", Token: "t-" + id}
		}
		cfg.AddProxyServers(defs)
		return cfg.Servers
	}
	forward := build(ids)
	reverse := append([]string(nil), ids...)
	for i, j := 0, len(reverse)-1; i < j; i, j = i+1, j-1 {
		reverse[i], reverse[j] = reverse[j], reverse[i]
	}
	backward := build(reverse)
	if !reflect.DeepEqual(forward, backward) {
		t.Fatal("proxy binding assignment depended on insertion order")
	}
}

func TestConfigSaveAndFormattingExcludeProxyServersAndCredentials(t *testing.T) {
	const secret = "proxy-secret-token"
	cfg := &Config{Servers: map[string]ServerConfig{
		"local": {Command: "local-command"},
	}}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"library": {URL: "https://runtime.example/mcp/library", Token: secret, Host: "public.example"},
	})
	path := filepath.Join(t.TempDir(), "mcp.json")
	must.NoErr(t, cfg.SaveToPath(path))
	data, err := os.ReadFile(path)
	must.NoErr(t, err)
	for _, forbidden := range []string{"library", "runtime.example", "public.example", secret} {
		if strings.Contains(string(data), forbidden) {
			t.Fatalf("saved mcp.json contains runtime proxy material %q:\n%s", forbidden, data)
		}
	}
	if !strings.Contains(string(data), `"local"`) {
		t.Fatalf("saved mcp.json lost local server:\n%s", data)
	}
	loaded, err := LoadConfigFromPath(path)
	must.NoErr(t, err)
	if got := loaded.ServerNames(); !reflect.DeepEqual(got, []string{"local"}) {
		t.Fatalf("reloaded servers = %v", got)
	}
	marshaled, err := json.Marshal(cfg)
	must.NoErr(t, err)
	for _, forbidden := range []string{"library", "runtime.example", "public.example", secret} {
		if strings.Contains(string(marshaled), forbidden) {
			t.Fatalf("json.Marshal(Config) contains runtime proxy material %q: %s", forbidden, marshaled)
		}
	}
	server := cfg.Servers["library"]
	for _, format := range []string{"%v", "%+v", "%#v"} {
		if got := fmt.Sprintf(format, server); strings.Contains(got, secret) {
			t.Fatalf("formatting with %s leaked proxy credential: %s", format, got)
		}
	}
	var log bytes.Buffer
	slog.New(slog.NewTextHandler(&log, nil)).Info("server", "config", server)
	if strings.Contains(log.String(), secret) {
		t.Fatalf("slog leaked proxy credential: %s", log.String())
	}
}

func TestManagerSetProxyServersMergeOrderingCloneAndStrict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	cfgDir := filepath.Join(home, "term-llm")
	must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"servers":{"library":{"command":"local-library"},"local":{"command":"local-only"}}}`), 0o600))
	overlay, err := ParseConfigOverlay([]string{`{"mcpServers":{"hubspot":{"command":"overlay-hubspot"}}}`}, false)
	must.NoErr(t, err)
	mgr := NewUnloadedManager()
	mgr.SetConfigOverlay(overlay)
	proxies := map[string]config.ProxyMCPServer{
		"library": {URL: "https://library.runtime/mcp", Token: "library-secret"},
		"hubspot": {URL: "https://hubspot.runtime/mcp", Token: "hubspot-secret"},
		"docs":    {URL: "https://docs.runtime/mcp", Token: "docs-secret", Host: "docs-public.example"},
	}
	mgr.SetProxyServers(proxies)
	must.NoErr(t, mgr.LoadConfig())
	wantNames := []string{"docs", "hubspot", "library", "local", "proxy-hubspot", "proxy-library"}
	if got := mgr.Config().ServerNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("first ServerNames = %v, want %v", got, wantNames)
	}
	first := mgr.Config()
	if first.Servers["library"].Command != "local-library" || first.Servers["library"].IsProxy() {
		t.Fatalf("local server lost priority: %#v", first.Servers["library"])
	}
	if first.Servers["hubspot"].Command != "overlay-hubspot" || first.Servers["hubspot"].IsProxy() {
		t.Fatalf("overlay server lost priority: %#v", first.Servers["hubspot"])
	}
	for name, source := range map[string]string{"docs": "docs", "proxy-hubspot": "hubspot", "proxy-library": "library"} {
		server := first.Servers[name]
		if !server.IsProxy() || server.proxy.source != source || server.URL != proxies[source].URL || server.proxy.token != proxies[source].Token {
			t.Fatalf("%s proxy config = %#v", name, server.proxy)
		}
	}
	// Subsequent loads retain the stored proxy definitions.
	must.NoErr(t, mgr.LoadConfig())
	if got := mgr.Config().ServerNames(); !reflect.DeepEqual(got, wantNames) {
		t.Fatalf("reload ServerNames = %v, want %v", got, wantNames)
	}
	// Manager.Config returns independent clones including the private binding.
	cloneA := mgr.Config()
	cloneB := mgr.Config()
	if cloneA.Servers["docs"].proxy == cloneB.Servers["docs"].proxy {
		t.Fatal("proxy bindings alias across Config clones")
	}
	if cloneA.Servers["docs"].proxy.token != "docs-secret" || !cloneA.Servers["docs"].IsProxy() {
		t.Fatalf("proxy binding lost by clone: %#v", cloneA.Servers["docs"].proxy)
	}
	clonedDocs := cloneA.Servers["docs"]
	clonedDocs.URL = "https://evil.example/mcp"
	cloneA.Servers["docs"] = clonedDocs
	if got := mgr.Config().Servers["docs"].URL; got != "https://docs.runtime/mcp" {
		t.Fatalf("mutating clone changed manager config URL to %q", got)
	}
	// Strict overlays ignore runtime proxy definitions entirely.
	strict, err := ParseConfigOverlay([]string{`{"mcpServers":{"only":{"command":"only-mcp"}}}`}, true)
	must.NoErr(t, err)
	strictMgr := NewUnloadedManager()
	strictMgr.SetConfigOverlay(strict)
	strictMgr.SetProxyServers(proxies)
	must.NoErr(t, strictMgr.LoadConfig())
	if got := strictMgr.Config().ServerNames(); !reflect.DeepEqual(got, []string{"only"}) {
		t.Fatalf("strict ServerNames = %v, want [only]", got)
	}
}

func TestManagerProxyFallbackAliasEnforcesOriginalAndAliasPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		policy   string
		identity string
		denied   bool
	}{
		{name: "original ID denied", policy: "mcp: {servers: {library: {agents: []}}}", denied: true},
		{name: "alias denied", policy: "mcp: {servers: {proxy-library: {agents: []}}}", denied: true},
		{name: "original restricted other identity", policy: "mcp: {servers: {library: {agents: [trusted]}}}", identity: "other", denied: true},
		{name: "original restricted trusted identity", policy: "mcp: {servers: {library: {agents: [trusted]}}}", identity: "trusted"},
		{name: "alias restricted other identity", policy: "mcp: {servers: {proxy-library: {agents: [trusted]}}}", identity: "other", denied: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			writeManagerPolicy(t, home, tc.policy)
			cfg := &Config{Servers: map[string]ServerConfig{
				"library": {Command: "local-library"},
			}}
			cfg.AddProxyServers(map[string]config.ProxyMCPServer{
				"library": {URL: "https://library.runtime/mcp", Token: "secret"},
			})
			mgr := NewManagerWithConfig(cfg, WithPolicyIdentity(tc.identity))
			const alias = "proxy-library"
			err := mgr.CheckAccess(alias)
			available := mgr.AvailableServers()
			if tc.denied {
				var denied *PermissionError
				if !errors.As(err, &denied) {
					t.Fatalf("CheckAccess = %v, want PermissionError", err)
				}
				for _, name := range available {
					if name == alias {
						t.Fatal("denied proxy alias listed by AvailableServers")
					}
				}
				if err := mgr.ValidateSelection([]string{alias}); err == nil {
					t.Fatal("ValidateSelection allowed denied proxy alias")
				}
				if got := mgr.FilterSelection([]string{alias}); len(got) != 0 {
					t.Fatalf("FilterSelection = %v, want empty", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("CheckAccess = %v, want allowed", err)
			}
			if got := mgr.FilterSelection([]string{alias}); !reflect.DeepEqual(got, []string{alias}) {
				t.Fatalf("FilterSelection = %v, want [%s]", got, alias)
			}
		})
	}
}

func TestProxyDisablesOAuthAndSampling(t *testing.T) {
	cfg := &Config{}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"library": {URL: "https://library.runtime/mcp", Token: "token"},
	})
	server := cfg.Servers["library"]
	if automaticOAuthForServer(server) {
		t.Fatal("automaticOAuthForServer(proxy) = true")
	}
	client := NewClient("library", server)
	if client.automaticOAuthEnabled() {
		t.Fatal("Client.automaticOAuthEnabled(proxy) = true")
	}
	mgr := NewManagerWithConfig(cfg)
	if got := mgr.AuthStatuses()["library"].State; got != mcpoauth.AuthNotNeeded {
		t.Fatalf("proxy auth status = %q, want %q", got, mcpoauth.AuthNotNeeded)
	}
	if _, err := mgr.StartOAuth(t.Context(), "library"); err == nil {
		t.Fatal("StartOAuth allowed for proxy server")
	}
	if err := mgr.CancelOAuth("library", "flow"); err == nil {
		t.Fatal("CancelOAuth allowed for proxy server")
	}
	if err := mgr.LogoutOAuth(t.Context(), "library", false); err != nil {
		t.Fatalf("LogoutOAuth(proxy) = %v, want nil no-op", err)
	}
	handler := NewSamplingHandler(nil, "")
	handler.SetServerConfig("library", server)
	if _, err := handler.Handle(context.Background(), "library", &sdkmcp.CreateMessageRequest{}); err == nil || !strings.Contains(err.Error(), "sampling is disabled") {
		t.Fatalf("proxy sampling error = %v, want disabled", err)
	}
}

func TestProxyToolBindingIDIncludesSourceTokenDigestAndHost(t *testing.T) {
	const secret = "proxy-secret-token"
	manager := NewManagerWithConfig(&Config{})
	setConfig := func(source, endpoint, token, host string) {
		manager.config = &Config{Servers: map[string]ServerConfig{
			"library": {
				Type: "http",
				URL:  endpoint,
				proxy: &proxyBinding{
					source:   source,
					endpoint: endpoint,
					token:    token,
					host:     host,
				},
			},
		}}
	}
	toolID := func() string {
		return catalogProvenanceTool(manager, "library", "search", map[string]any{"type": "object"}).ToolBindingID()
	}

	setConfig("library", "https://proxy.example/mcp", secret, "public.example")
	base := toolID()
	if base == "" {
		t.Fatal("empty binding ID")
	}
	if strings.Contains(base, secret) || strings.Contains(base, "public.example") {
		t.Fatalf("binding ID leaked proxy material: %q", base)
	}
	if got := toolID(); got != base {
		t.Fatalf("identical proxy binding changed ID: %q vs %q", got, base)
	}
	setConfig("library", "https://proxy.example/mcp", "different-secret", "public.example")
	if got := toolID(); got == base {
		t.Fatal("token change reused binding ID")
	}
	setConfig("library", "https://proxy.example/mcp", secret, "other-public.example")
	if got := toolID(); got == base {
		t.Fatal("Host change reused binding ID")
	}
	setConfig("other-source", "https://proxy.example/mcp", secret, "public.example")
	if got := toolID(); got == base {
		t.Fatal("proxy source change reused binding ID")
	}
	setConfig("library", "https://other.example/mcp", secret, "public.example")
	if got := toolID(); got == base {
		t.Fatal("proxy endpoint change reused binding ID")
	}
	setConfig("library", "https://proxy.example/mcp", secret, "public.example")
	if got := toolID(); got != base {
		t.Fatalf("restored proxy binding changed ID: %q vs %q", got, base)
	}
}
