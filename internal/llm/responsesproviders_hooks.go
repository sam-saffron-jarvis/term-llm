package llm

import (
	rp "github.com/term-llm/term-llm/internal/llm/providers/responsesproviders"
)

// The Responses-dependent providers (OpenAI, ChatGPT, Copilot, Grok, OpenCode
// Zen and OpenCode Go) live in providers/responsesproviders; this installs the
// root-owned hooks.

func init() {
	rp.ParentHooks = rp.Hooks{
		StaticModelEntries: func(providerType string) []rp.StaticModelEntry {
			entries := ProviderModels[providerType]
			out := make([]rp.StaticModelEntry, 0, len(entries))
			for _, entry := range entries {
				out = append(out, rp.StaticModelEntry{
					ID:               entry.ID,
					InputLimit:       entry.InputLimit,
					OutputLimit:      entry.OutputLimit,
					ReasoningEfforts: entry.ReasoningEfforts,
				})
			}
			return out
		},
		ConfigBaseModelAndEffortForProvider: configBaseModelAndEffortForProvider,
	}
}

var (
	grok46ReasoningEfforts = rp.Grok46ReasoningEfforts()
)
