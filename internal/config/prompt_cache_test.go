package config

import (
	"os"
	"strings"
	"testing"
)

func TestPromptCacheConfig(t *testing.T) {
	for _, tc := range []struct{ yaml, want, wantErr string }{
		{yaml: "default_provider: anthropic\n", want: PromptCacheAuto},
		{yaml: "prompt_cache: 1H\n", want: PromptCacheLong},
		{yaml: "prompt_cache: 5m\n", want: PromptCacheShort},
		{yaml: "prompt_cache: 2h\n", wantErr: "invalid prompt_cache"},
	} {
		t.Run(tc.yaml, func(t *testing.T) {
			configHome := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", configHome)
			writeTestConfig(t, configHome, tc.yaml)
			cfg, err := Load()
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("Load error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.PromptCacheMode(); got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
	if got := (*Config)(nil).PromptCacheMode(); got != PromptCacheAuto {
		t.Fatalf("nil config mode = %q", got)
	}
}

func TestPromptCacheWarmingIsOnUnlessTurnedOff(t *testing.T) {
	for yaml, want := range map[string]bool{"": true, "prompt_cache_warming: true\n": true, "prompt_cache_warming: false\n": false} {
		t.Setenv("XDG_CONFIG_HOME", t.TempDir())
		path, err := GetConfigPath()
		if err != nil {
			t.Fatal(err)
		}
		if err := WritePrivateConfigFile(path, []byte("default_provider: openai\n"+yaml)); err != nil {
			t.Fatal(err)
		}
		check := func(when string) {
			t.Helper()
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.PromptCacheWarmingEnabled(); got != want {
				t.Errorf("%q %s: enabled = %v, want %v", yaml, when, got, want)
			}
		}
		check("loaded")
		// Setup wizards save a fresh config.
		if err := Save(&Config{DefaultProvider: "anthropic"}); err != nil {
			t.Fatal(err)
		}
		check("after setup")
		saved, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(saved), "prompt_cache_warming") == want {
			t.Errorf("%q saved as:\n%s", yaml, saved)
		}
	}
	if !(*Config)(nil).PromptCacheWarmingEnabled() || !(&Config{}).PromptCacheWarmingEnabled() {
		t.Error("an unset value turns warming off")
	}
}
