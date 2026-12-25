package config

import (
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProxyClassificationSelectionDoesNotBindSameNamedInferenceAlias(t *testing.T) {
	local := "providers:\n  typesafe:\n    type: openai\n    base_url: https://chat.example.test/v1\n"
	for _, providers := range [][]proxyDiscoveredProvider{
		nil,
		{familyProvider("typesafe", "classification", familyRoute("typesafe", "typesafe", "/jev/"))},
	} {
		cfg, _ := loadFamilyProxy(t, proxyDiscoveryPayload{Providers: providers}, "  providers: [typesafe]\n", local)
		if p := cfg.Providers["typesafe"]; p.BaseURL != "https://chat.example.test/v1" || p.ProxyBinding != "" {
			t.Fatal("classifier selection also changed inference alias")
		}
	}
}

func TestProxyDiscoveryRejectsMisclassifiedKnownRoutes(t *testing.T) {
	for _, p := range []proxyDiscoveredProvider{
		familyProvider("typesafe", "inference", familyRoute("typesafe", "typesafe", "/jev/")),
		familyProvider("jina", "classification", familyRoute("jina", "jina", "/embed/")),
		familyProvider("work", "classification", familyRoute("one", "typesafe", "/one/"), familyRoute("two", "typesafe", "/two/")),
	} {
		if _, err := validateDiscoveryPayload(proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{p}}); err == nil || !strings.Contains(err.Error(), "invalid classification route") {
			t.Errorf("malformed provider %q (%s) was not rejected: %v", p.ID, p.Family, err)
		}
	}
}

func TestProxyClassifierDefaultRequiresExplicitSettingAndBoundRoute(t *testing.T) {
	providers := []proxyDiscoveredProvider{
		familyProvider("openai-decisions", "classification", familyRoute("openai-decisions", "openai-decisions", "/decisions/")),
	}
	for _, tc := range []struct {
		name, proxyExtra, local, want string
		setDefault, bound             bool
	}{
		{name: "discovery alone", want: "typesafe", bound: true},
		{name: "configured on proxy", want: "openai", setDefault: true, bound: true},
		{name: "local override", local: "classify:\n  default_provider: typesafe\n", want: "typesafe", setDefault: true, bound: true},
		{name: "direct exception", proxyExtra: "  direct: [openai-decisions]\n", want: "typesafe", setDefault: true},
		{name: "allowlist excludes route", proxyExtra: "  providers: [typesafe]\n", want: "typesafe", setDefault: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := proxyDiscoveryPayload{Providers: providers}
			if tc.setDefault {
				payload.Defaults = map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}}
			}
			cfg, root := loadFamilyProxy(t, payload, tc.proxyExtra, tc.local)
			p, err := cfg.Classify.ResolveProvider("")
			if err != nil || p.Type != tc.want {
				t.Fatalf("default classifier = %q, %v; want %q", p.Type, err, tc.want)
			}
			p, err = cfg.Classify.ResolveProvider("openai")
			must.NoErr(t, err)
			endpoint, token, managed, err := p.ProxyConnection()
			if err != nil || managed != tc.bound || tc.bound && (endpoint != root+"/decisions" || token != familyProxyToken) {
				t.Errorf("Decisions binding: endpoint %q, managed = %v, err = %v", endpoint, managed, err)
			}
		})
	}
}

func TestProxyNamedClassifierBindings(t *testing.T) {
	payload := proxyDiscoveryPayload{
		Providers: []proxyDiscoveredProvider{
			familyProvider("typesafe", "classification", familyRoute("typesafe", "typesafe", "/personal/")),
			familyProvider("jev-work", "classification", familyRoute("work-route", "typesafe", "/work/")),
		},
		Defaults: map[string]proxyDiscoveredDefault{"classify": {Provider: "jev-work", Route: "work-route"}},
	}
	cfg, root := loadFamilyProxy(t, payload, "", "")
	if cfg.Classify.DefaultProvider != "jev-work" || !slices.Contains(cfg.Classify.ProviderNames(), "jev-work") {
		t.Fatalf("wrong classifier default or names: %q, %v", cfg.Classify.DefaultProvider, cfg.Classify.ProviderNames())
	}
	for name, path := range map[string]string{"typesafe": "/personal", "jev-work": "/work"} {
		p, err := cfg.Classify.ResolveProvider(name)
		endpoint, token, managed, connErr := p.ProxyConnection()
		if err != nil || p.Type != "typesafe" || !managed || connErr != nil || endpoint != root+path || token != familyProxyToken {
			t.Fatalf("wrong binding for %s: %q, %v, %v", name, endpoint, err, connErr)
		}
	}
	const local = "classify:\n  providers:\n    jev-work:\n      type: openai\n      model: local-model\n"
	cfg, _ = loadFamilyProxy(t, payload, "  providers: [jev-work]\n", local)
	if _, err := cfg.Classify.ResolveProvider("jev-work"); err == nil || !strings.Contains(err.Error(), "requires classify.providers.jev-work.type") {
		t.Fatalf("mismatched classifier type: %v", err)
	}
	for _, catalog := range []proxyDiscoveryPayload{payload, {}} {
		cfg, _ = loadFamilyProxy(t, catalog, "  direct: [jev-work]\n", local)
		p, err := cfg.Classify.ResolveProvider("jev-work")
		if _, _, managed, _ := p.ProxyConnection(); err != nil || managed || p.Model != "local-model" || cfg.Classify.DefaultProvider != "typesafe" {
			t.Fatalf("direct classifier changed with grant: %v", err)
		}
	}
}
