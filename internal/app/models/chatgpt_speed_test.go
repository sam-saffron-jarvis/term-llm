package models

import (
	"encoding/json"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatGPTModelSpeedOutput(t *testing.T) {
	models := []core.ModelInfo{
		{ID: "gpt-sol", ReasoningEfforts: []string{"low", "high"}, ServiceTiers: []core.ModelServiceTier{
			{ID: "ultrafast", Description: "Lowest latency"}, {ID: "priority", Name: "Fast", Description: "2x speed, increased usage"},
		}},
		{ID: "gpt-astra", ServiceTiers: []core.ModelServiceTier{{ID: "priority", Description: "Hidden Fast-only detail"}}},
		{ID: "plain"},
	}
	for _, jsonOutput := range []bool{false, true} {
		reader, writer, err := os.Pipe()
		must.NoErr(t, err)
		defer reader.Close()
		old := os.Stdout
		os.Stdout = writer
		opts := Options{JSON: jsonOutput}
		err = opts.writeModels(&config.Config{}, "chatgpt", config.ProviderTypeChatGPT, models)
		os.Stdout = old
		_ = writer.Close()
		must.NoErr(t, err)
		output, err := io.ReadAll(reader)
		must.NoErr(t, err)
		if jsonOutput {
			var parsed []core.ModelInfo
			if err := json.Unmarshal(output, &parsed); err != nil || len(parsed) != 3 || len(parsed[0].ServiceTiers) != 2 || parsed[0].ServiceTiers[0].Description != "Lowest latency" {
				t.Fatalf("JSON did not preserve catalog tiers: %s (%v)", output, err)
			}
			continue
		}
		for _, want := range []string{
			"(effort: low, high) (speed: fast, ultrafast)\n    fast: 2x speed, increased usage · ultrafast: Lowest latency\n",
			"max] (speed: fast)\n  plain ",
			"    chatgpt:\n      model: <model-name>\n      service_tier: fast",
			"--provider chatgpt:gpt-sol-ultrafast, --provider chatgpt:gpt-astra-fast",
		} {
			if !strings.Contains(string(output), want) {
				t.Errorf("output missing %q:\n%s", want, output)
			}
		}
		if strings.Contains(string(output), "Hidden Fast-only detail") {
			t.Errorf("Fast-only descriptions must not add a second line: %s", output)
		}
	}
}

func TestChatGPTModelSpeedOmitsEmptySanitizedDescriptions(t *testing.T) {
	summary, detail := chatGPTSpeedSummary([]core.ModelServiceTier{
		{ID: "priority", Name: "Fast", Description: "\t\x1b[31m\n"},
		{ID: "ultrafast", Name: "Ultrafast", Description: "\t  Lowest latency \n"},
	})
	if summary != " (speed: fast, ultrafast)" || detail != "ultrafast: Lowest latency" {
		t.Errorf("unexpected speed lines: %q / %q", summary, detail)
	}
}

func TestChatGPTFastOnlySpeedHintDoesNotAdvertiseUltrafast(t *testing.T) {
	reader, writer, err := os.Pipe()
	must.NoErr(t, err)
	defer reader.Close()
	old := os.Stdout
	os.Stdout = writer
	printChatGPTSpeedExamples("chatgpt", []core.ModelInfo{{ID: "astra", AdditionalSpeedTiers: []string{"fast"}}})
	os.Stdout = old
	_ = writer.Close()
	output, err := io.ReadAll(reader)
	must.NoErr(t, err)
	if strings.Contains(string(output), "ultrafast") || !strings.Contains(string(output), "chatgpt:astra-fast") {
		t.Errorf("unexpected Fast-only hint: %s", output)
	}
}
