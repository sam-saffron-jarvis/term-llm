package responsesproviders

import (
	"context"
	"slices"
	"time"
)

// Astra63 is shared by the two Responses adapters. Their capabilities and
// limits differ; the public API catalog is not an OAuth entitlement.
const Astra63 = "gpt-6.3-astra"

// OpenAIAstra63 describes the public Responses API, not the Codex catalog.
// See https://developers.openai.com/api/docs/models/gpt-6.3-astra.
func OpenAIAstra63() ModelInfo {
	return ModelInfo{
		ID: Astra63, InputLimit: 922_000, OutputLimit: 128_000,
		InputModalities:         []string{"text", "image", "audio"},
		ReasoningModes:          []string{"persistent"},
		PersistentBudgetSeconds: 86400,
		ReasoningEfforts:        []string{"low", "medium", "high", "xhigh", "max"},
	}
}

func (cache *chatGPTModelsCache) normalize() {
	for i := range cache.Models {
		info := &cache.Models[i]
		if slices.Contains(info.ReasoningEfforts, "persistent") {
			// A pre-mode cache lost the modalities and budget. Keep the IDs
			// for offline discovery but refresh before admitting either feature.
			cache.FetchedAt = time.Time{}
		}
		if len(info.ReasoningEfforts) != 0 {
			info.ReasoningEfforts = chatGPTWireReasoningEfforts(info.ReasoningEfforts)
		}
		info.DefaultReasoningEffort = chatGPTWireReasoningEffort(info.DefaultReasoningEffort)
	}
}

func (p *ChatGPTProvider) astraCapability(ctx context.Context, model, capability string) bool {
	if model != Astra63 {
		return false
	}
	catalog, fresh, err := p.chatGPTModelFacts(ctx)
	if err != nil || !fresh {
		return false
	}
	for _, info := range catalog {
		if info.ID != model {
			continue
		}
		switch capability {
		case "audio":
			return slices.Contains(info.InputModalities, "audio")
		case "persistent":
			return info.PersistentBudgetSeconds >= 86400 && slices.Contains(info.ReasoningModes, "persistent")
		}
	}
	return false
}
