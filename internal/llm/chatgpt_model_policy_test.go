package llm

import (
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestChatGPTSpeedWireModelPolicy(t *testing.T) {
	const base = "gpt-6.2-sol"
	const selection = base + "-low-ultrafast"
	catalog := []core.ModelInfo{
		{ID: base, ReasoningEfforts: []string{"low", "high"}, AdditionalSpeedTiers: []string{"ultrafast"}},
		{ID: base + "-high"},
	}
	for _, tc := range []struct {
		name, rule, effectiveEffort string
		fresh, want                 bool
	}{
		{"supported suffix on allowed base", base, "low", true, true},
		{"matching effort pin", base + "-low", "low", true, true},
		{"explicit speed selection pin", selection, "low", true, true},
		{"supported effective effort on allowed base", base, "high", true, true},
		{"supported effective effort outside pin", base + "-low", "high", true, false},
		{"exact speed pin cannot change effort", selection, "high", true, false},
		{"unsupported effective effort", base, "medium", true, false},
		{"speed suffix is not a wire effort", base, "low-ultrafast", true, false},
		{"stale catalog cannot admit a suffix", base, "low", false, false},
		{"stale catalog cannot reinterpret literal pin", selection, "low", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{Providers: map[string]config.ProviderConfig{
				"chatgpt": {AllowedModels: []string{tc.rule}},
			}}
			err := checkChatGPTSpeedWireModel(cfg, "chatgpt", selection, base, tc.effectiveEffort, catalog, tc.fresh)
			if got := err == nil; got != tc.want {
				t.Fatalf("allowed = %v, want %v (error: %v)", got, tc.want, err)
			}
		})
	}
}
