package llm

import "github.com/term-llm/term-llm/internal/llm/providers/bedrock"

// bedrockReasoningEfforts returns the effort levels for a Bedrock model. OpenAI
// models accept the same levels there as on OpenAI's own API.
func bedrockReasoningEfforts(model string) []string {
	if name, ok := bedrock.OpenAIModelName(model); ok {
		return reasoningEffortsForProviderBaseModel("openai", name)
	}
	switch {
	case isClaudeOpusModelName(model), isClaudeFableModelName(model):
		return cloneEfforts(claudeBinOpusEffortVariants)
	case isClaudeSonnetModelName(model):
		return cloneEfforts(claudeBinSonnetEffortVariants)
	}
	return nil
}
