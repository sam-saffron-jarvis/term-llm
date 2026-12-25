package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestEmbedProvidersLoadFromFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("TEI_KEY", "secret")
	writeTestConfig(t, home, `embed:
  provider: tei
  providers:
    tei:
      type: openai_compatible
      base_url: $(printf https://tei.example.test/v1/)
      api_key: ${TEI_KEY}
      model: Qwen/Qwen3-Embedding-8B
      headers: {X-Team: search}
`)
	cfg, err := Load()
	must.NoErr(t, err)
	conn, err := cfg.Embed.ResolveProvider("tei")
	must.NoErr(t, err)
	if conn.Endpoint.BaseURL != "https://tei.example.test/v1" || conn.APIKey != "secret" || conn.Model != "Qwen/Qwen3-Embedding-8B" || conn.Endpoint.Headers["X-Team"] != "search" {
		t.Fatalf("connection = %+v", conn)
	}
	if names := cfg.Embed.ProviderNames(); !slices.Contains(names, "tei") || !slices.Contains(names, "gemini") {
		t.Fatalf("names = %v", names)
	}
	var paths []string
	for _, spec := range NamedProviderKeySpecs(cfg) {
		if strings.HasPrefix(spec.Path, "embed.") {
			paths = append(paths, spec.Path)
			secret := strings.HasSuffix(spec.Path, ".api_key") || strings.HasSuffix(spec.Path, ".headers")
			if !IsKnownKey(spec.Path) || spec.Sensitive != secret {
				t.Errorf("wrong key spec: %+v", spec)
			}
		}
	}
	if len(paths) != 5 {
		t.Fatalf("embedding keys = %v", paths)
	}
	for key, want := range map[string]bool{
		"embed.providers.tei.headers.X-Team": true, "embed.providers.tei": true,
		"embed.providers.tei.typo": false, "embed.providers..model": false,
	} {
		if IsKnownKey(key) != want {
			t.Errorf("IsKnownKey(%q) = %t", key, !want)
		}
	}
}

func TestEmbedProviderValidation(t *testing.T) {
	for name, tc := range map[string]struct{ entry, want string }{
		"built-in name": {"openai: {base_url: https://x.test/v1}", "configure embed.openai"},
		"colon":         {`"a:b": {base_url: https://x.test/v1}`, "must not contain a colon"},
		"type":          {"tei: {type: gemini, base_url: https://x.test/v1}", `type must be "openai_compatible"`},
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			writeTestConfig(t, home, "embed:\n  providers:\n    "+tc.entry+"\n")
			if _, err := Load(); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Load error = %v, want %q", err, tc.want)
			}
		})
	}
	c := EmbedConfig{Providers: map[string]EmbedProviderConfig{"tei": {Model: "m"}}}
	for name, want := range map[string]string{"tei": "base_url is required", "missing": "unknown embedding provider: missing"} {
		if _, err := c.ResolveProvider(name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ResolveProvider(%q) = %v, want %q", name, err, want)
		}
	}
}

func namedEmbeddingProvider(id, mount string) proxyDiscoveredProvider {
	p := familyProvider(id, "embeddings", familyRoute(id, "openai-embeddings", mount))
	p.Config = &proxyprofile.ClientProviderConfig{Model: "proxy-model"}
	return p
}

func TestProxyNamedEmbeddingProvider(t *testing.T) {
	payload := proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{namedEmbeddingProvider("tei", "/tei/")}}
	// Resolving any of these would fail: the approved route must replace them.
	const local = "embed:\n  providers:\n    tei:\n      base_url: file:///missing/url\n      api_key: file:///missing/key\n"
	for _, tc := range []struct{ name, proxyExtra, local, model string }{
		{"discovered", "", "", "proxy-model"},
		{"listed", "  providers: [tei]\n", "", "proxy-model"},
		{"local settings", "", local, "proxy-model"},
		{"local model", "", local + "      model: mine\n", "mine"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, root := loadFamilyProxy(t, payload, tc.proxyExtra, tc.local)
			conn, err := cfg.Embed.ResolveProvider("tei")
			if err != nil || conn.Endpoint.BaseURL != root+"/tei" || conn.APIKey != familyProxyToken || conn.Model != tc.model {
				t.Fatalf("connection = %+v, %v", conn, err)
			}
			if _, chat := cfg.Providers["tei"]; chat {
				t.Fatal("embedding provider appeared as a chat provider")
			}
			if cfg.Embed.Provider != "" {
				t.Fatalf("discovery selected embed.provider %q", cfg.Embed.Provider)
			}
		})
	}
	for name, extra := range map[string]string{"direct": "  direct: [tei]\n", "not listed": "  providers: []\n"} {
		t.Run(name, func(t *testing.T) {
			cfg, _ := loadFamilyProxy(t, payload, extra, "embed:\n  providers:\n    tei: {base_url: https://tei.example.test/v1, model: mine}\n")
			conn, err := cfg.Embed.ResolveProvider("tei")
			if err != nil || conn.Endpoint.BaseURL != "https://tei.example.test/v1" || conn.APIKey != "" {
				t.Fatalf("connection = %+v, %v", conn, err)
			}
		})
	}
	t.Run("selected without grant", func(t *testing.T) {
		cfg, _ := loadFamilyProxy(t, proxyDiscoveryPayload{}, "  providers: [openai-embeddings]\n", "")
		if _, err := cfg.Embed.ResolveProvider("openai-embeddings"); err == nil || !strings.Contains(err.Error(), "not enabled and granted") {
			t.Fatalf("ungranted provider error = %v", err)
		}
	})
}

func TestProxyDiscoveryRejectsMalformedEmbeddingProviders(t *testing.T) {
	jina := familyProvider("jina", "embeddings", familyRoute("jina", "jina", "/jina/"))
	jina.Config = &proxyprofile.ClientProviderConfig{Model: "x"}
	for want, p := range map[string]proxyDiscoveredProvider{
		"invalid embeddings route": familyProvider("tei", "inference", familyRoute("tei", "openai-embeddings", "/tei/")),
		"client config outside":    jina,
	} {
		if _, err := validateDiscoveryPayload(proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{p}}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", want, err)
		}
	}
	// A name that a newer client reserves is skipped, not fatal.
	catalog, err := validateDiscoveryPayload(proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{namedEmbeddingProvider("openai", "/tei/")}})
	if err != nil || len(catalog.Providers) != 0 {
		t.Fatalf("reserved name: %v, %v", catalog, err)
	}
}

func TestProxyEmbeddingDefault(t *testing.T) {
	payload := proxyDiscoveryPayload{
		Providers: []proxyDiscoveredProvider{
			namedEmbeddingProvider("tei", "/tei/"),
			familyProvider("voyage", "embeddings", familyRoute("voyage", "voyage", "/voyage/")),
		},
	}
	for _, tc := range []struct{ name, route, extra, want string }{
		{"no default", "", "", ""},
		{"named", "tei", "", "tei"},
		{"built-in", "voyage", "", "voyage"},
		{"local key does not count as a choice", "tei", "embed: {gemini: {api_key: k}}\n", "tei"},
		{"local choice wins", "tei", "embed: {provider: gemini}\n", "gemini"},
		{"direct exception", "tei", "  direct: [tei]\n", ""},
		{"not in allowlist", "tei", "  providers: [voyage]\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload.Defaults = nil
			if tc.route != "" {
				payload.Defaults = map[string]proxyDiscoveredDefault{"embed": {Provider: tc.route, Route: tc.route}}
			}
			cfg, _ := loadFamilyProxy(t, payload, tc.extra, "")
			if cfg.Embed.Provider != tc.want {
				t.Fatalf("embed.provider = %q, want %q", cfg.Embed.Provider, tc.want)
			}
		})
	}
}
