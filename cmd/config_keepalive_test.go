package cmd

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"gopkg.in/yaml.v3"
)

// Tuning a shorthand must not drop it, above all an opt-out.
func TestConfigSetKeepsThePromptCacheKeepaliveShorthand(t *testing.T) {
	for _, shorthand := range []string{"true", "false"} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		for _, args := range [][]string{
			{"prompt_cache_keepalive", shorthand},
			{"prompt_cache_keepalive.interval", "2m"},
			{"providers.chatgpt.prompt_cache_keepalive", shorthand},
			{"providers.chatgpt.prompt_cache_keepalive.max_requests", "4"},
		} {
			if err := configSet(nil, args); err != nil {
				t.Fatal(err)
			}
		}
		cfg, err := config.LoadWithoutCredentials()
		if err != nil {
			t.Fatal(err)
		}
		global, chatgpt := cfg.PromptCacheKeepalive, cfg.Providers["chatgpt"].PromptCacheKeepalive
		if global == nil || global.Enabled == nil || *global.Enabled != (shorthand == "true") || global.Interval.String() != "2m0s" ||
			chatgpt == nil || chatgpt.Enabled == nil || *chatgpt.Enabled != (shorthand == "true") || chatgpt.MaxRequests != 4 {
			path, _ := config.GetConfigPath()
			saved, _ := os.ReadFile(path)
			t.Errorf("%s: saved as\n%s", shorthand, saved)
		}
	}
}

func TestConfigShowsThePromptCacheKeepaliveShorthand(t *testing.T) {
	var root yaml.Node
	if err := yaml.Unmarshal([]byte("prompt_cache_keepalive: false\nproviders:\n  chatgpt:\n    prompt_cache_keepalive: true\nexec:\n"), &root); err != nil {
		t.Fatal(err)
	}
	keys, unknown := map[string]bool{}, map[string]bool{}
	extractConfigKeys(&root, "", keys, unknown)
	if len(unknown) != 0 {
		t.Errorf("unknown keys: %v", unknown)
	}
	var out strings.Builder
	printAnnotatedConfig(&out, config.GetDefaults(), keys, unknown, &root, true, nil)
	for _, want := range []string{"\nprompt_cache_keepalive: false", "\n    prompt_cache_keepalive: true", "\nexec:\n"} {
		if !strings.Contains("\n"+out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}

// editKeepalive runs config set on yaml and returns the file.
func editKeepalive(t *testing.T, yaml, key, value string) (string, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := config.GetConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.WritePrivateConfigFile(path, []byte(yaml)); err != nil {
		t.Fatal(err)
	}
	setErr := configSet(nil, []string{key, value})
	saved, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(saved), setErr
}

func TestConfigSetKeepaliveBooleanKeepsItsTuning(t *testing.T) {
	for _, scope := range []struct{ key, before string }{
		{"prompt_cache_keepalive", ""},
		{"providers.chatgpt.prompt_cache_keepalive", "providers:\n  chatgpt:\n    "},
		{"Providers.ChatGPT.Prompt_Cache_Keepalive", "providers:\n  chatgpt:\n    "},
	} {
		for _, enabled := range []string{"true", "false"} {
			for _, old := range []string{"", "enabled: true, ", "enabled: false, "} {
				yaml := scope.before + "prompt_cache_keepalive: {" + old + "interval: 1h, max_requests: 1}\n"
				saved, err := editKeepalive(t, yaml, scope.key, enabled)
				if err != nil {
					t.Fatal(err)
				}
				cfg, err := config.LoadWithoutCredentials()
				if err != nil {
					t.Fatal(err)
				}
				got := cfg.PromptCacheKeepalivePolicy()("chatgpt")
				if got.Enabled == nil || *got.Enabled != (enabled == "true") || got.Interval != time.Hour || got.MaxRequests != 1 {
					t.Errorf("set %s %s on\n%s\nsaved\n%s", scope.key, enabled, yaml, saved)
				}
			}
		}
	}
}

// Aliases elsewhere, and those an edit only replaces for itself, are fine.
func TestConfigSetAllowsSafeEditsNearAliases(t *testing.T) {
	const yaml = `providers:
  openai: &p
    model: &m gpt-6
    prompt_cache_keepalive: {enabled: false, max_requests: 2}
  anthropic:
    <<: *p
    model: *m
    Prompt_Cache_Keepalive: false
`
	for key, value := range map[string]string{
		"providers.anthropic.model":                               "other",
		"providers.anthropic.prompt_cache_keepalive.max_requests": "4",
		"providers.chatgpt.prompt_cache_keepalive":                "true",
	} {
		if saved, err := editKeepalive(t, yaml, key, value); err != nil {
			t.Errorf("set %s: %v", key, err)
		} else if cfg, err := config.LoadWithoutCredentials(); err != nil {
			t.Errorf("set %s: %v\n%s", key, err, saved)
		} else {
			policy := cfg.PromptCacheKeepalivePolicy()
			if a, o := policy("anthropic"), policy("openai"); a.Enabled == nil || *a.Enabled || o.Enabled == nil || *o.Enabled || o.MaxRequests != 2 || cfg.Providers["openai"].Model != "gpt-6" {
				t.Errorf("set %s saved:\n%s", key, saved)
			}
		}
	}
}

func TestConfigSetRefusalLeavesTheFileAlone(t *testing.T) {
	const yaml = "providers:\n  openai:\n    prompt_cache_keepalive: &off false\n  anthropic:\n    prompt_cache_keepalive: *off\n"
	for key, value := range map[string]string{
		"providers.anthropic.prompt_cache_keepalive.max_requests": "4",
		"providers.openai.prompt_cache_keepalive":                 "true",
	} {
		if saved, err := editKeepalive(t, yaml, key, value); err == nil || saved != yaml {
			t.Errorf("set %s: error = %v, file:\n%s", key, err, saved)
		}
	}
}

func TestConfigGetReadsEitherKeepaliveForm(t *testing.T) {
	const global, provider = "prompt_cache_keepalive", "providers.chatgpt.prompt_cache_keepalive"
	for _, tc := range []struct{ yaml, key, want string }{
		{"prompt_cache_keepalive: false\n", global + ".enabled", "false\n"},
		{"prompt_cache_keepalive: {enabled: true}\n", global, "true\n"},
		{"providers: {chatgpt: {prompt_cache_keepalive: true}}\n", provider + ".enabled", "true\n"},
		{"providers: {chatgpt: {prompt_cache_keepalive: {enabled: false, interval: 1h}}}\n", provider, "false\n"},
		{"prompt_cache_keepalive: {interval: 1h}\n", global, ""},
		{"prompt_cache_keepalive: false\n", global + ".interval", ""},
		{"prompt_cache_keepalive:\n", global + ".enabled", ""},
	} {
		if _, err := editKeepalive(t, tc.yaml, "exec.suggestions", "3"); err != nil {
			t.Fatal(err)
		}
		var err error
		got := captureStdout(t, func() { err = configGet(nil, []string{tc.key}) })
		if got != tc.want || (err == nil) != (tc.want != "") {
			t.Errorf("%s in %q: got %q, %v; want %q", tc.key, tc.yaml, got, err, tc.want)
		}
	}
}
