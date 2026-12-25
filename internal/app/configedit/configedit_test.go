package configedit

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Such an edit could drop an opt-out or change another provider.
func TestPrepareRefusesUnsafeEdits(t *testing.T) {
	const (
		scalar   = "providers:\n  openai:\n    prompt_cache_keepalive: &off false\n  anthropic:\n    prompt_cache_keepalive: *off\n"
		mapping  = "providers:\n  openai:\n    prompt_cache_keepalive: &k {max_requests: 1}\n  anthropic:\n    prompt_cache_keepalive: *k\n"
		provider = "providers:\n  openai: &p\n    prompt_cache_keepalive: false\n  anthropic: *p\n"
		field    = "providers:\n  openai:\n    prompt_cache_keepalive: {enabled: &off false}\n  anthropic:\n    prompt_cache_keepalive: {enabled: *off}\n"
		merged   = "providers:\n  openai: &p\n    prompt_cache_keepalive: false\n  anthropic:\n    <<: *p\n    model: x\n"
		all      = "shared: &all\n  Anthropic:\n    prompt_cache_keepalive: false\nproviders:\n  <<: *all\n"
		// Adding enabled would leave two spellings of it, and either could win.
		fields = "prompt_cache_keepalive: &defaults {Enabled: true}\nproviders:\n  chatgpt:\n    prompt_cache_keepalive: {<<: *defaults, max_requests: 1}\n"
	)
	const openai, anthropic = "providers.openai.prompt_cache_keepalive", "providers.anthropic.prompt_cache_keepalive"
	for _, tc := range []struct{ yaml, key, value, want string }{
		{scalar, anthropic + ".max_requests", "4", "shared"},
		{scalar, anthropic, "true", "shared"},
		{scalar, openai + ".max_requests", "4", "shared"},
		{scalar, openai, "true", "shared"},
		{mapping, anthropic, "true", "shared"},
		{mapping, anthropic + ".interval", "1m", "shared"},
		{mapping, openai, "true", "shared"},
		{mapping, openai + ".max_requests", "9", "shared"},
		{provider, anthropic + ".max_requests", "4", "shared"},
		{provider, openai, "true", "shared"},
		{provider, "providers.anthropic.model", "x", "shared"},
		{field, openai, "true", "shared"},
		{field, openai + ".enabled", "true", "shared"},
		{merged, anthropic + ".max_requests", "4", "shared"},
		{merged, anthropic, "true", "shared"},
		{all, anthropic + ".max_requests", "4", "shared"},
		{fields, "providers.chatgpt.prompt_cache_keepalive", "false", "shared"},
		{fields, "providers.chatgpt.prompt_cache_keepalive.enabled", "false", "shared"},
		{"prompt_cache_keepalive: &off false\nother: *off\n", "prompt_cache_keepalive.max_requests", "4", "shared"},
		{"off: &off false\nprompt_cache_keepalive: *off\n", "prompt_cache_keepalive.max_requests", "4", "shared"},
		{"prompt_cache_keepalive: false\nPrompt_Cache_Keepalive: true\n", "prompt_cache_keepalive.max_requests", "4", "duplicate"},
		{"prompt_cache_keepalive: off\n", "prompt_cache_keepalive.max_requests", "4", "invalid value"},
		{"prompt_cache_keepalive: {max_requests: 1}\n", "prompt_cache_keepalive", "yes", "must be true or false"},
	} {
		var root yaml.Node
		must.NoErr(t, yaml.Unmarshal([]byte(tc.yaml), &root))
		if _, err := Prepare(&root, strings.Split(tc.key, "."), tc.value); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("set %s %s on\n%s\nerror = %v, want %q", tc.key, tc.value, tc.yaml, err, tc.want)
		}
	}
}
