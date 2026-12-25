package config

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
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
			must.NoErr(t, err)
			if got := cfg.PromptCacheMode(); got != tc.want {
				t.Fatalf("mode = %q, want %q", got, tc.want)
			}
		})
	}
	if got := (*Config)(nil).PromptCacheMode(); got != PromptCacheAuto {
		t.Fatalf("nil config mode = %q", got)
	}
}
