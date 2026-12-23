package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

func loadKeepalive(t *testing.T, yaml string) (*Config, error) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeTestConfig(t, home, yaml)
	return LoadWithoutCredentials()
}

func TestPromptCacheKeepalivePrecedence(t *testing.T) {
	const plan = "providers:\n  anthropic-plan:\n    type: anthropic\n    prompt_cache_keepalive: "
	on, off := new(true), new(false)
	type want map[string]PromptCacheKeepalive
	for name, tc := range map[string]struct {
		yaml string
		want want
	}{
		"unset":           {"default_provider: openai\n", want{"openai": {}, "anthropic": {}}},
		"on everywhere":   {"prompt_cache_keepalive: true\n", want{"openai": {Enabled: on}, "anthropic": {Enabled: on}}},
		"off everywhere":  {"prompt_cache_keepalive: false\n", want{"openai": {Enabled: off}, "anthropic": {Enabled: off}}},
		"one provider on": {plan + "true\n", want{"anthropic-plan": {Enabled: on}, " Anthropic-PLAN ": {Enabled: on}, "anthropic": {}}},
		"except one":      {"prompt_cache_keepalive: true\n" + plan + "false\n", want{"anthropic-plan": {Enabled: off}, "anthropic": {Enabled: on}}},
		"only one":        {"prompt_cache_keepalive: false\n" + plan + "true\n", want{"anthropic-plan": {Enabled: on}, "anthropic": {Enabled: off}}},
		"tuning doesn't enable": {"prompt_cache_keepalive: {interval: 27m}\n" + plan + "{interval: 1m, max_requests: 1}\n",
			want{"anthropic-plan": {Interval: time.Minute, MaxRequests: 1}, "anthropic": {Interval: 27 * time.Minute}}},
		"each field inherits": {"prompt_cache_keepalive: {enabled: true, interval: 2m, max_requests: 24}\n" + plan + "{interval: 30s}\n",
			want{"anthropic-plan": {on, 30 * time.Second, 24}, "anthropic": {on, 2 * time.Minute, 24}}},
		"shorthand inherits the rest": {"prompt_cache_keepalive: {interval: 24h, max_requests: 7}\n" + plan + "true\n",
			want{"anthropic-plan": {on, 24 * time.Hour, 7}, "openai": {nil, 24 * time.Hour, 7}}},
		"empty inherits": {"prompt_cache_keepalive: {enabled: false}\n" + plan + "{}\n", want{"anthropic-plan": {Enabled: off}}},
		"null inherits":  {"prompt_cache_keepalive: {enabled: true}\n" + plan + "\n", want{"anthropic-plan": {Enabled: on}}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := loadKeepalive(t, tc.yaml)
			if err != nil {
				t.Fatal(err)
			}
			policy := cfg.PromptCacheKeepalivePolicy()
			for provider, want := range tc.want {
				if got := policy(provider); !reflect.DeepEqual(got, want) {
					t.Errorf("%s: got %+v, want %+v", provider, got, want)
				}
			}
		})
	}
	if got := (*Config)(nil).PromptCacheKeepalivePolicy()("anthropic"); got != (PromptCacheKeepalive{}) {
		t.Errorf("without a config: %+v", got)
	}
}

// A proxy supplies everything else about the provider.
func TestPromptCacheKeepaliveOverridesADiscoveredProvider(t *testing.T) {
	payload := proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{
		familyProvider("anthropic-plan", "inference", familyRoute("plan", "anthropic", "/plan/")),
	}}
	cfg, root := loadFamilyProxy(t, payload, "  providers: [anthropic-plan]\n", "providers:\n  anthropic-plan:\n    prompt_cache_keepalive: {max_requests: 1}\n")
	provider := cfg.Providers["anthropic-plan"]
	if InferProviderType("anthropic-plan", provider.Type) != ProviderTypeAnthropic || !strings.HasPrefix(provider.BaseURL, root) {
		t.Fatalf("type %q at %q", provider.Type, provider.BaseURL)
	}
	if got := cfg.PromptCacheKeepalivePolicy()("anthropic-plan"); got.MaxRequests != 1 || got.Enabled != nil {
		t.Errorf("settings = %+v", got)
	}
}

func TestPromptCacheKeepaliveRejectsInvalidValues(t *testing.T) {
	for value, want := range map[string]string{
		`"true"`: "must be true, false, or a mapping",
		`1`:      "must be true, false, or a mapping",
		`[true]`: "must be true, false, or a mapping",

		`{enabled: "yes"}`:                      "enabled must be true or false",
		`{enabled: 1}`:                          "enabled must be true or false",
		`{interval: ""}`:                        "interval must be a duration",
		`{interval: 0}`:                         "interval must be a duration",
		`{interval: 0s}`:                        "interval must be a duration",
		`{interval: -5m}`:                       "interval must be a duration",
		`{interval: 270}`:                       "interval must be a duration",
		`{interval: 29s}`:                       "interval must be a duration",
		`{interval: 24h1s}`:                     "interval must be a duration",
		`{interval: 9999999999h}`:               "interval must be a duration",
		`{interval: soon}`:                      "interval must be a duration",
		`{max_requests: 0}`:                     "max_requests must be a whole number",
		`{max_requests: -1}`:                    "max_requests must be a whole number",
		`{max_requests: 25}`:                    "max_requests must be a whole number",
		`{max_requests: 2.5}`:                   "max_requests must be a whole number",
		`{max_requests: "3"}`:                   "max_requests must be a whole number",
		`{max_requests: true}`:                  "max_requests must be a whole number",
		`{max_requests: 18446744073709551617}`:  "max_requests must be a whole number",
		`{max_requests: 18446744073709551615}`:  "max_requests must be a whole number",
		`{max_requests: unlimited}`:             "max_requests must be a whole number",
		`{max_request: 1}`:                      "unknown key prompt_cache_keepalive.max_request",
		`{enabled: true, interval: 1m, ttl: 1}`: "unknown key prompt_cache_keepalive.ttl",
	} {
		for level, yaml := range map[string]string{
			"global":   "prompt_cache_keepalive: " + value + "\n",
			"provider": "providers:\n  openai:\n    prompt_cache_keepalive: " + value + "\n",
		} {
			if _, err := loadKeepalive(t, yaml); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s %s: error = %v, want %q", level, value, err, want)
			}
		}
	}
}

// Asking for a request after Claude's cache has expired is a mistake, unless the
// interval is meant for other providers.
func TestPromptCacheKeepaliveIntervalOutlastingClaudesCache(t *testing.T) {
	for yaml, valid := range map[string]bool{
		"providers:\n  anthropic:\n    prompt_cache_keepalive: {interval: 4m45s}\n":                               true,
		"providers:\n  anthropic:\n    prompt_cache_keepalive: {interval: 4m46s}\n":                               false,
		"providers:\n  work:\n    type: anthropic\n    prompt_cache_keepalive: {enabled: false, interval: 27m}\n": false,
		"providers:\n  chatgpt:\n    prompt_cache_keepalive: {interval: 27m}\n":                                   true,
		"prompt_cache_keepalive: {interval: 27m}\nproviders:\n  anthropic:\n    prompt_cache_keepalive: true\n":   true,
	} {
		_, err := loadKeepalive(t, yaml)
		if (err == nil) != valid || (err != nil && !strings.Contains(err.Error(), "must be at most 4m45s")) {
			t.Errorf("%q: error = %v, want valid = %v", yaml, err, valid)
		}
	}
}

func TestSaveKeepsPromptCacheKeepalive(t *testing.T) {
	const existing = `default_provider: chatgpt
prompt_cache_keepalive: false
providers:
  chatgpt:
    prompt_cache_keepalive: {enabled: true, interval: 27m0s, max_requests: 6}
  openai:
    prompt_cache_keepalive: true
`
	if _, err := loadKeepalive(t, existing); err != nil {
		t.Fatal(err)
	}
	save := func(cfg *Config) func(string) PromptCacheKeepalive {
		t.Helper()
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
		saved, err := LoadWithoutCredentials()
		if err != nil {
			t.Fatal(err)
		}
		return saved.PromptCacheKeepalivePolicy()
	}
	on, off := new(true), new(false)
	chatgpt := PromptCacheKeepalive{on, 27 * time.Minute, 6}

	// Setup saves a fresh config, here without the openai provider.
	policy := save(&Config{DefaultProvider: "chatgpt", Providers: map[string]ProviderConfig{"chatgpt": {Model: "gpt-6-luna"}}})
	for provider, want := range map[string]PromptCacheKeepalive{"chatgpt": chatgpt, "openai": {Enabled: off}, "anthropic": {Enabled: off}} {
		if got := policy(provider); !reflect.DeepEqual(got, want) {
			t.Errorf("after setup, %s: got %+v, want %+v", provider, got, want)
		}
	}

	// A loaded config keeps its own values, and new ones win.
	cfg, err := LoadWithoutCredentials()
	if err != nil {
		t.Fatal(err)
	}
	cfg.PromptCacheKeepalive = &PromptCacheKeepalive{MaxRequests: 2}
	policy = save(cfg)
	if got := policy("chatgpt"); !reflect.DeepEqual(got, chatgpt) {
		t.Errorf("after a change, chatgpt: got %+v", got)
	}
	if got := policy("anthropic"); got != (PromptCacheKeepalive{MaxRequests: 2}) {
		t.Errorf("after a change, anthropic: got %+v", got)
	}
}

func TestSaveLeavesUnsetPromptCacheKeepaliveOut(t *testing.T) {
	if _, err := loadKeepalive(t, "default_provider: openai\n"); err != nil {
		t.Fatal(err)
	}
	if err := Save(&Config{DefaultProvider: "anthropic", Providers: map[string]ProviderConfig{"anthropic": {}}}); err != nil {
		t.Fatal(err)
	}
	path, err := GetConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(saved), "keepalive") {
		t.Errorf("saved:\n%s", saved)
	}
}
