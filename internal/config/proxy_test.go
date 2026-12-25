package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProxyMaterializationSkipsLocalSecretsAndUsesAllValidBindings(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-materialize.example.test", Token: strings.Repeat("t", 40)}, Providers: map[string]ProviderConfig{"openai": {APIKey: "$(touch should-not-run)", Headers: map[string]string{"Authorization": "$(touch also-not-run)"}}, "grok": {Type: ProviderTypeGrok, APIKey: "$(false)"}}}
	must.NoErr(t, cfg.materializeProxy(&fileSettings{}))
	for _, p := range proxyprofile.All() {
		for _, b := range p.Bindings {
			if strings.HasPrefix(b.Root, "providers.") {
				continue
			}
			f, ok := proxyStringFieldValue(&cfg, b.Root)
			if !ok {
				t.Errorf("unknown binding root %s", b.Root)
			}
			if _, ok := proxyStringFieldValue(&cfg, b.Key); b.Key != "" && !ok {
				t.Errorf("unknown credential binding %s", b.Key)
			}
			if p.ID != "exa-mcp" && p.ID != "youcom" && p.ID != "keenable" && p.ID != "jina-reader" && !strings.HasPrefix(f, cfg.Proxy.URL+"/") {
				t.Errorf("unbound %s=%q", b.Root, f)
			}
		}
	}
	pc := cfg.Providers["openai"]
	if pc.APIKey != cfg.Proxy.Token || pc.ProxyBinding == "" || len(pc.Headers) > 0 {
		t.Fatal("did not replace unused local credentials")
	}
	must.NoErr(t, pc.ResolveForInference())
	grok := cfg.Providers["grok"]
	must.NoErr(t, ValidateProviderCompatibility("grok", &grok))
	if b, ok := proxyclient.Lookup(cfg.Providers["chatgpt"].BaseURL + "/responses"); !ok || b.Kind != "chatgpt" {
		t.Fatal("no endpoint-scoped account binding")
	}
}
func proxyStringFieldValue(c *Config, path string) (string, bool) {
	f, ok := proxyStringField(reflect.ValueOf(c).Elem(), strings.Split(path, "."))
	if !ok {
		return "", false
	}
	return f.String(), true
}

func TestProxyExplicitRootsCannotSilentlyBypassCustody(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-explicit.example.test", Token: strings.Repeat("t", 40), Direct: []string{"gemini"}}, Providers: map[string]ProviderConfig{"openai": {BaseURL: "https://direct.example.test/v1", APIKey: "local-key"}, "gemini": {APIKey: "gemini-local"}}}
	file := &fileSettings{values: map[string]any{"providers": map[string]any{"openai": map[string]any{"base_url": "https://direct.example.test/v1"}}}}
	must.NoErr(t, cfg.materializeProxy(file))
	if cfg.Providers["openai"].APIKey != cfg.Proxy.Token || cfg.Providers["openai"].BaseURL != unavailableProxyEndpoint(cfg.Proxy.URL, "openai") || cfg.Providers["openai"].ProxyBinding == "" {
		t.Fatal("explicit base URL silently bypassed proxy custody")
	}
	if cfg.Providers["gemini"].APIKey != "gemini-local" || cfg.Providers["gemini"].ProxyBinding != "" {
		t.Fatal("explicit proxy.direct exception lost local credentials")
	}
}
func TestProxyCustomProviderCannotShadowAccountRoute(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-shadow.example.test", Token: strings.Repeat("t", 40)}, Providers: map[string]ProviderConfig{"gemini-live": {Type: ProviderTypeChatGPT}}}
	if err := cfg.materializeProxy(&fileSettings{}); err == nil {
		t.Fatal("account delegation was silently replaced by a static credential binding")
	}
}

func TestProxyURLAndMissingTokenReject(t *testing.T) {
	for _, u := range []string{"http://remote.test", "https://u:secret@remote.test", "https://remote.test/?secret=1", "https://remote.test/#fragment", "https://remote.test/../x"} {
		if _, err := proxyRoot(u); err == nil {
			t.Errorf("accepted %s", u)
		}
	}
	for _, u := range []string{"http://127.0.0.1:123", "http://localhost:123", "https://remote.test"} {
		must.NoErr(t, must.ErrOf(proxyRoot(u)))
	}
}
func TestProxyScopedTokenFileAndNoVendorCommandExecution(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	must.NoErr(t, os.WriteFile(tokenFile, []byte(strings.Repeat("s", 40)), 0600))
	marker := filepath.Join(dir, "should-not-exist")
	cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-file.example.test", Token: "file://" + tokenFile}, Providers: map[string]ProviderConfig{"openai": {APIKey: "$(touch " + marker + ")"}}}
	must.NoErr(t, cfg.materializeProxy(&fileSettings{}))
	p := cfg.Providers["openai"]
	must.NoErr(t, p.ResolveCredentials("openai"))
	must.NoErr(t, p.ResolveForInference())
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("vendor credential command executed")
	}
}

func TestProxyCustomAndAncillaryRootsRequireExplicitDirectException(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-custom-required.example.test", Token: strings.Repeat("r", 40)}, Providers: map[string]ProviderConfig{"household": {Type: ProviderTypeOpenAICompat, BaseURL: "https://custom.example.test/v1", APIKey: "$(must-not-run)"}}}
	cfg.Image.OpenAI.BaseURL = "https://api.openai.com/v1"
	must.NoErr(t, cfg.materializeProxy(nil))
	if got := cfg.Providers["household"]; got.BaseURL != unavailableProxyEndpoint(cfg.Proxy.URL, "openai-compatible") || got.APIKey != cfg.Proxy.Token || got.ProxyBinding == "" {
		t.Fatalf("custom root escaped custody: %+v", got)
	}
	if !strings.HasPrefix(cfg.Image.OpenAI.BaseURL, cfg.Proxy.URL+"/") {
		t.Fatal("ancillary root escaped custody")
	}
}

func TestProxyExactChatURLIsBlockedRatherThanSilentlyChangingOperation(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	for _, kind := range []ProviderType{ProviderTypeOpenAICompat, ProviderTypeVLLM} {
		t.Run(string(kind), func(t *testing.T) {
			cfg := Config{Proxy: ProxyConfig{URL: "https://proxy-exact-" + strings.ReplaceAll(string(kind), "_", "-") + ".example.test", Token: strings.Repeat("x", 40)}, Providers: map[string]ProviderConfig{"exact-service": {Type: kind, URL: "https://vendor.example.test/custom/generate", APIKey: "$(must-not-execute)"}}}
			must.NoErr(t, cfg.materializeProxy(nil))
			pc := cfg.Providers["exact-service"]
			if err := pc.ResolveForInference(); err == nil || !strings.Contains(err.Error(), "exact url endpoints") {
				t.Fatalf("exact operation silently changed: %v", err)
			}
			if pc.APIKey != "" || pc.ResolvedAPIKey != "" {
				t.Fatal("gated exact endpoint retained local credentials")
			}
		})
	}
}

func TestProxyDirectCannotSilentlyMixOpenCodeGoCredentialDomains(t *testing.T) {
	for _, child := range []string{"opencode-go-messages", "opencode-go-gemini"} {
		cfg := Config{Proxy: ProxyConfig{URL: "https://family-exception.example.test", Token: strings.Repeat("f", 40), Direct: []string{child}}}
		if err := cfg.materializeProxy(nil); err == nil || !strings.Contains(err.Error(), "opencode-go as a whole") {
			t.Fatalf("partial direct domain accepted for %s: %v", child, err)
		}
	}
}

func TestProxyOpenCodeGoUsesConsolidatedProviderNamespaces(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{
		Proxy: ProxyConfig{URL: "https://opencode-consolidated.example.test/proxy", Token: strings.Repeat("c", 40)},
		Providers: map[string]ProviderConfig{
			"household": {Type: ProviderTypeOpenCodeGo, BaseURL: "https://vendor.example.test/v1", APIKey: "local-household"},
			"work":      {Type: ProviderTypeOpenCodeGo, APIKey: "local-work"},
		},
	}
	must.NoErr(t, cfg.materializeProxy(nil))
	for _, name := range []string{"opencode-go", "household", "work"} {
		root := unavailableProxyEndpoint(cfg.Proxy.URL, "opencode-go")
		pc := cfg.Providers[name]
		if pc.BaseURL != root || pc.ProxyBinding != root || pc.APIKey != cfg.Proxy.Token || pc.ResolvedAPIKey != cfg.Proxy.Token {
			t.Fatalf("%s did not use its consolidated root and scoped credential", name)
		}
		for _, suffix := range []string{"", "/messages", "/gemini"} {
			binding, ok := proxyclient.Lookup(root + suffix)
			if !ok || binding.Root != root+suffix || binding.Token != cfg.Proxy.Token || binding.Kind != "" {
				t.Errorf("%s missing explicit protocol binding %s", name, suffix)
			}
		}
		for _, protocol := range []string{"messages", "gemini"} {
			if binding, ok := proxyclient.Related(root, "opencode-go-"+protocol); !ok || binding.Root != root+"/"+protocol {
				t.Errorf("%s cannot resolve its own %s namespace", name, protocol)
			}
			if _, ok := proxyclient.Lookup(root + "-" + protocol); ok {
				t.Errorf("%s synthesized legacy sibling %s", name, protocol)
			}
		}
	}
}

func TestProxyOpenCodeGoWholeFamilyDirectException(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{
		Proxy: ProxyConfig{URL: "https://opencode-family-direct.example.test", Token: strings.Repeat("d", 40), Direct: []string{"opencode-go"}},
		Providers: map[string]ProviderConfig{
			"opencode-go": {Type: ProviderTypeOpenCodeGo, BaseURL: "https://vendor.example.test/default", APIKey: "local-default"},
			"household":   {Type: ProviderTypeOpenCodeGo, BaseURL: "https://vendor.example.test/household", APIKey: "local-household"},
		},
	}
	want := make(map[string]ProviderConfig)
	for name, pc := range cfg.Providers {
		want[name] = pc
	}
	must.NoErr(t, cfg.materializeProxy(nil))
	for name, original := range want {
		if !reflect.DeepEqual(cfg.Providers[name], original) {
			t.Errorf("%s did not retain its local configuration", name)
		}
		for _, suffix := range []string{"", "/messages", "/gemini", "-messages", "-gemini"} {
			if _, ok := proxyclient.Lookup(cfg.Proxy.URL + "/" + name + suffix); ok {
				t.Errorf("direct family registered proxy root %s%s", name, suffix)
			}
		}
	}
}

func TestProxyOpenCodeGoNamedDirectExceptionIsIsolated(t *testing.T) {
	stubEmptyProxyDiscovery(t)
	cfg := Config{
		Proxy: ProxyConfig{URL: "https://opencode-named-direct.example.test", Token: strings.Repeat("n", 40), Direct: []string{"household"}},
		Providers: map[string]ProviderConfig{
			"household": {Type: ProviderTypeOpenCodeGo, BaseURL: "https://vendor.example.test/custom", APIKey: "local-household"},
		},
	}
	must.NoErr(t, cfg.materializeProxy(nil))
	if pc := cfg.Providers["household"]; pc.ProxyBinding != "" || pc.APIKey != "local-household" || pc.BaseURL != "https://vendor.example.test/custom" {
		t.Fatal("named direct exception lost local configuration")
	}
	for _, suffix := range []string{"", "/messages", "/gemini", "-messages", "-gemini"} {
		if _, ok := proxyclient.Lookup(cfg.Proxy.URL + "/household" + suffix); ok {
			t.Errorf("direct named provider registered proxy root %s", suffix)
		}
	}
	for _, suffix := range []string{"", "/messages", "/gemini"} {
		root := unavailableProxyEndpoint(cfg.Proxy.URL, "opencode-go") + suffix
		if binding, ok := proxyclient.Lookup(root); !ok || binding.Root != root {
			t.Errorf("named direct exception disabled the default provider root %s", suffix)
		}
	}
}
