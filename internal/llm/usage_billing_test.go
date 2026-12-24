package llm

import (
	"context"
	"io"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestProviderBilling(t *testing.T) {
	for _, key := range append(claudeRedirectEnv, "OPENAI_BASE_URL") {
		t.Setenv(key, "")
	}
	const route = "https://proxy.example/route"
	managed := func(kind config.ProviderType, bills string) config.ProviderConfig {
		return config.ProviderConfig{Type: kind, BaseURL: route, ProxyBinding: route, ProxyBills: bills}
	}
	for _, tc := range []struct {
		name string
		pc   config.ProviderConfig
		want core.BillingMode
	}{
		{"openai", config.ProviderConfig{}, core.BillingMetered},
		{"bedrock", config.ProviderConfig{}, core.BillingMetered},
		{"chatgpt", config.ProviderConfig{}, core.BillingSubscription},
		{"claude-bin", config.ProviderConfig{}, core.BillingSubscription},
		{"ollama", config.ProviderConfig{}, core.BillingUnknown},
		{"mine", config.ProviderConfig{Type: config.ProviderTypeOpenAICompat, BaseURL: "https://llm.example/v1"}, core.BillingUnknown},
		// Someone else's server behind a familiar provider type.
		{"openai", config.ProviderConfig{BaseURL: "https://llm.example/v1"}, core.BillingUnknown},
		{"venice", config.ProviderConfig{BaseURL: "https://llm.example/v1"}, core.BillingUnknown},
		{"claude-bin", config.ProviderConfig{Env: map[string]string{"ANTHROPIC_BASE_URL": "https://llm.example"}}, core.BillingUnknown},
		// A managed route says which native profile it carries.
		{"bedrock", managed(config.ProviderTypeBedrock, "pay_as_you_go"), core.BillingMetered},
		{"claude-bin", managed(config.ProviderTypeClaudeBin, "plan"), core.BillingSubscription},
		{"custom", managed(config.ProviderTypeOpenAICompat, "unspecified"), core.BillingUnknown},
		{"anthropic", managed(config.ProviderTypeAnthropic, ""), core.BillingUnknown},
	} {
		if got := providerBilling(tc.name, tc.pc); got != tc.want {
			t.Errorf("%s %+v: got %q, want %q", tc.name, tc.pc, got, tc.want)
		}
	}
}

type billingProvider struct {
	*retryStreamingProvider
	events []core.Event
}

func (p billingProvider) Stream(ctx context.Context, _ core.Request) (core.Stream, error) {
	core.PromptWarmCapture(ctx)(core.PromptWarm{Send: func(context.Context) (core.Usage, error) {
		return *p.events[0].Use, nil
	}})
	return &billingStream{p.events}, nil
}

type billingStream struct{ events []core.Event }

func (s *billingStream) Close() error { return nil }
func (s *billingStream) Recv() (core.Event, error) {
	if len(s.events) == 0 {
		return core.Event{}, io.EOF
	}
	event := s.events[0]
	s.events = s.events[1:]
	return event, nil
}

// Claude Code reports the calls of a tool loop as checkpoints and the whole
// turn at the end, so both need the evidence.
func TestRetryProviderStampsBilling(t *testing.T) {
	receipt := core.UsageBilling{Mode: core.BillingReported, ReportedCostUSD: 2}
	for mode, want := range map[core.BillingMode]core.UsageBilling{
		core.BillingSubscription: {Provider: "work", Mode: core.BillingSubscription},
		core.BillingMetered:      {Provider: "work", Mode: core.BillingReported, ReportedCostUSD: 2},
		core.BillingUnknown:      {Provider: "work"},
	} {
		source := &core.Usage{InputTokens: 1, Billing: receipt}
		provider := &RetryProvider{providerKey: "work", billing: mode, config: DefaultRetryConfig(), inner: billingProvider{events: []core.Event{
			{Type: core.EventUsageCheckpoint, Use: source}, {Type: core.EventUsage, Use: source}, {Type: core.EventDone},
		}}}
		var warm core.PromptWarm
		ctx := core.WithPromptWarmCapture(t.Context(), func(w core.PromptWarm) { warm = w })
		stream, err := provider.Stream(ctx, core.Request{})
		if err != nil {
			t.Fatal(err)
		}
		seen := 0
		for {
			event, err := stream.Recv()
			if err != nil {
				break
			}
			if event.Use != nil {
				seen++
				if event.Use.Billing != want {
					t.Errorf("%q %s: billing %+v, want %+v", mode, event.Type, event.Use.Billing, want)
				}
			}
		}
		stream.Close()
		if usage, err := warm.Send(t.Context()); err != nil || usage.Billing != want {
			t.Errorf("%q cache repeat: billing %+v (%v), want %+v", mode, usage.Billing, err, want)
		}
		if seen != 2 || source.Billing != receipt {
			t.Errorf("%q: saw %d usage events; source now %+v", mode, seen, source.Billing)
		}
	}
}
