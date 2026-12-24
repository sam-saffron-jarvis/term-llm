package llm

import "testing"

// OpenAI models on Bedrock keep the limits and efforts they have on OpenAI's API.
func TestBedrockOpenAIModelMetadata(t *testing.T) {
	luna := []string{"none", "low", "medium", "high", "xhigh", "max"}
	for _, tc := range []struct {
		model, base, effort string
		efforts             []string
		input, output       int
	}{
		{"global.openai.gpt-6-luna", "global.openai.gpt-6-luna", "", luna, 922_000, 128_000},
		{"us.openai.gpt-6-luna-xhigh", "us.openai.gpt-6-luna", "xhigh", luna, 922_000, 128_000},
		{"openai.gpt-6.1-sol-none", "openai.gpt-6.1-sol-none", "", nil, 922_000, 128_000},
		{"openai.gpt-oss-120b-1:0", "openai.gpt-oss-120b-1:0", "", nil, 0, 0},
		{"claude-sonnet-4-6-high", "claude-sonnet-4-6", "high", []string{"low", "medium", "high"}, 980_000, 128_000},
	} {
		if base, effort := BaseModelAndEffortForProvider("bedrock", tc.model); base != tc.base || effort != tc.effort {
			t.Errorf("%s: base = %q, effort = %q, want %q %q", tc.model, base, effort, tc.base, tc.effort)
		}
		if got := ReasoningEffortsForProviderModel("bedrock", tc.model); !equalSlice(got, tc.efforts) {
			t.Errorf("%s: efforts = %v, want %v", tc.model, got, tc.efforts)
		}
		if got := InputLimitForProviderModel("bedrock", tc.model); got != tc.input {
			t.Errorf("%s: input limit = %d, want %d", tc.model, got, tc.input)
		}
		if got := OutputLimitForModel(tc.model); got != tc.output {
			t.Errorf("%s: output limit = %d, want %d", tc.model, got, tc.output)
		}
	}
}
