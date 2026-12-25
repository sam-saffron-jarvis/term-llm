package costs

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/modelsdev"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const haikuCatalogFixture = `{"anthropic":{"models":{"claude-haiku-5-5":{"cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125,"tiers":[{"input":0.5,"output":2.5,"cache_read":0.05,"cache_write":0.625,"tier":{"type":"context","size":100000}}]}}}}}`

func proxyCatalog(t *testing.T, body string) *modelsdev.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, body) }))
	defer server.Close()
	client := modelsdev.NewClient(t.TempDir(), server.Client())
	client.Endpoint = server.URL
	must.NoErr(t, client.Refresh(context.Background()))
	// The upstream is gone before any request is priced: only the snapshot is used.
	return client
}

// finalizeWith prices rec from a catalog alone, without operator price cards.
func finalizeWith(rec *requesthistory.Record, route providerplan.Route, catalog *modelsdev.Client) {
	Finalize(rec, route, catalog, func() ([]pricing.MoneyRate, error) { return nil, nil })
}

func haikuObserved() usagetap.ObservedUsage {
	return usagetap.ObservedUsage{Protocol: usagetap.Messages, Usage: usagetap.Usage{Model: "claude-haiku-5-5", Tier: "standard", Source: usagetap.Reported, Turns: 1, Input: 2, Output: 19, CachedInput: 0, CacheWrite: 36098}}
}
func quotedMoney(m pricing.Money) *pricing.Money {
	if m.Billing != "plan" {
		return &m
	}
	if m.APIEquivalent == nil {
		return nil
	}
	e := m.APIEquivalent
	return &pricing.Money{Kind: e.Kind, Amount: e.Amount, Currency: e.Currency, Source: e.Source, AsOf: e.AsOf, Rate: e.Rate, Reason: e.Reason}
}
func TestMoneyModelsDevHaikuPlanAndAPI(t *testing.T) {
	for _, billing := range []string{"plan", "pay_as_you_go"} {
		t.Run(billing, func(t *testing.T) {
			catalog := proxyCatalog(t, haikuCatalogFixture)
			route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: billing}
			observed := haikuObserved()
			rec := requesthistory.Record{Outcome: "complete", Usage: &observed}
			finalizeWith(&rec, route, catalog)
			q := quotedMoney(*rec.Money)
			if q == nil || q.Kind != "estimated" || q.Amount == nil || *q.Amount != 4522 || q.Source != "models.dev/anthropic" || q.AsOf == "" || q.Rate == nil {
				t.Fatalf("Haiku catalog quote: %+v", q)
			}
			if !strings.Contains(q.Reason, "catalog default rate") {
				t.Fatal("cache lifetime assumption missing", q.Reason)
			}
			if billing == "plan" && (rec.Money.Amount != nil || rec.Money.Kind != "included") {
				t.Fatal("hypothetical price became spending", rec.Money)
			}
		})
	}
}
func TestMoneyModelsDevAgyPlanUsesGoogleCatalog(t *testing.T) {
	catalog := proxyCatalog(t, `{"google":{"models":{"gemini-3.5-flash-lite":{"cost":{"input":0.3,"output":2.5,"cache_read":0.03}}}}}`)
	route := providerplan.Route{Name: "agy", Upstream: "https://daily-cloudcode-pa.googleapis.com", Account: "agy", Billing: "plan"}
	tap := usagetap.ForResponse("/v1internal:streamGenerateContent", "text/event-stream")
	tap.Feed([]byte("data: {\"response\":{\"modelVersion\":\"gemini-3.5-flash-lite\",\"usageMetadata\":{\"promptTokenCount\":10995,\"candidatesTokenCount\":62,\"totalTokenCount\":11057}}}\n\n"))
	observed := usagetap.ObservedUsage{Protocol: usagetap.Gemini, Usage: tap.Finish(true)}
	rec := requesthistory.Record{Outcome: "complete", Usage: &observed}
	finalizeWith(&rec, route, catalog)
	q := quotedMoney(*rec.Money)
	// 10995 * 0.30 + 62 * 2.50 = 3298.5 + 155 micros.
	if q == nil || q.Kind != "estimated" || q.Amount == nil || *q.Amount != 3454 || q.Source != "models.dev/google" {
		t.Fatalf("agy catalog quote: %+v", q)
	}
	if rec.Money.Amount != nil || rec.Money.Kind != "included" {
		t.Fatal("hypothetical price became spending", rec.Money)
	}
}
func TestMoneyModelsDevContextTierBoundary(t *testing.T) {
	catalog := proxyCatalog(t, haikuCatalogFixture)
	route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "plan"}
	for _, test := range []struct{ input, want int64 }{{100000, 10000}, {100001, 50001}} {
		o := haikuObserved()
		o.Usage.Input = test.input
		o.Usage.Output = 0
		o.Usage.CacheWrite = 0
		m := finishRequestMoneyUsingCatalog(offlineMoneyInput(route, o), route, &o, nil, newCatalogMoney(catalog, route))
		q := quotedMoney(m)
		if q == nil || q.Amount == nil || *q.Amount != test.want {
			t.Fatalf("input %d: %+v", test.input, q)
		}
	}
	o := haikuObserved()
	o.Usage.Turns = 2
	m := finishRequestMoneyUsingCatalog(offlineMoneyInput(route, o), route, &o, nil, newCatalogMoney(catalog, route))
	if m.APIEquivalent.Amount != nil {
		t.Fatal("aggregated context priced as one request", m)
	}
}
func TestMoneyModelsDevPrecedenceAndIncompleteRates(t *testing.T) {
	catalog := proxyCatalog(t, haikuCatalogFixture)
	route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "plan"}
	o := haikuObserved()
	in := offlineMoneyInput(route, o)
	card := pricing.MoneyRate{Provider: route.Name, Model: in.Model, Tier: in.Tier, Currency: "EUR", Source: "operator", AsOf: "2026-11-16", Input: moneyPtr(1000000), Output: moneyPtr(2000000), CacheRead: moneyPtr(0), CacheWrite: moneyPtr(3000000)}
	m := finishRequestMoneyUsingCatalog(in, route, &o, []pricing.MoneyRate{card}, newCatalogMoney(catalog, route))
	if m.APIEquivalent.Source != "operator" || m.APIEquivalent.Currency != "EUR" {
		t.Fatal("catalog displaced override", m.APIEquivalent)
	}
	card.CacheWrite = nil
	m = finishRequestMoneyUsingCatalog(in, route, &o, []pricing.MoneyRate{card}, newCatalogMoney(catalog, route))
	if m.APIEquivalent.Amount != nil {
		t.Fatal("catalog filled explicit card hole", m.APIEquivalent)
	}
	// Even for a bundled model, an incomplete newer catalog entry is authoritative.
	catalog = proxyCatalog(t, `{"anthropic":{"models":{"claude-opus-5":{"cost":{"input":5,"output":25,"cache_read":0.5}}}}}`)
	o.Usage.Model = "claude-opus-5"
	m = finishRequestMoneyUsingCatalog(offlineMoneyInput(route, o), route, &o, nil, newCatalogMoney(catalog, route))
	if m.APIEquivalent.Amount != nil {
		t.Fatal("bundled write price filled missing catalog rate", m.APIEquivalent)
	}
}
func TestMoneyModelsDevUnknownEvidence(t *testing.T) {
	catalog := proxyCatalog(t, haikuCatalogFixture)
	route := providerplan.Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "plan"}
	for _, test := range []struct {
		name   string
		change func(*usagetap.ObservedUsage)
	}{
		{"unknown cache", func(o *usagetap.ObservedUsage) { o.Usage.CachedInput = -1 }},
		{"unknown writes", func(o *usagetap.ObservedUsage) { o.Usage.CacheWrite = -1 }},
		{"ambiguous", func(o *usagetap.ObservedUsage) { o.Usage.Ambiguous = true }},
		{"priority", func(o *usagetap.ObservedUsage) { o.Usage.Tier = "priority" }},
		{"unknown model", func(o *usagetap.ObservedUsage) { o.Usage.Model = "haiku" }},
		{"wrong protocol", func(o *usagetap.ObservedUsage) { o.Protocol = usagetap.Ollama }},
	} {
		t.Run(test.name, func(t *testing.T) {
			o := haikuObserved()
			test.change(&o)
			m := finishRequestMoneyUsingCatalog(offlineMoneyInput(route, o), route, &o, nil, newCatalogMoney(catalog, route))
			if m.APIEquivalent == nil || m.APIEquivalent.Amount != nil {
				t.Fatal("unknown evidence became price", m.APIEquivalent)
			}
		})
	}
}
func TestMoneyModelsDevBedrockReturnedModel(t *testing.T) {
	const model = "anthropic.claude-haiku-4-5-20251001-v1:0"
	catalog := proxyCatalog(t, `{"amazon-bedrock":{"models":{
		"anthropic.claude-haiku-4-5-20251001-v1:0":{"cost":{"input":1.1,"output":5.5,"cache_read":0.11,"cache_write":1.375}},
		"global.anthropic.claude-haiku-4-5-20251001-v1:0":{"cost":{"input":1,"output":5}}
	}},"anthropic":{"models":{"claude-haiku-4-5":{"cost":{"input":1,"output":5}}}}}`)
	route := providerplan.Route{Name: "work", Account: "prod", Upstream: "https://bedrock-runtime.us-west-2.amazonaws.com", Billing: "pay_as_you_go"}
	for _, tc := range []struct {
		model    string
		protocol usagetap.Protocol
		want     int64
	}{
		{model, usagetap.Bedrock, 1283}, // 1076 * 1.10 + 18 * 5.50, rounded once in micros.
		{"global." + model, usagetap.Bedrock, 1166},
		{"us." + model, usagetap.Bedrock, 0}, // No exact catalog entry in this snapshot.
		{"claude-haiku-4-5", usagetap.Bedrock, 0},
		{"", usagetap.Bedrock, 0},
		{model, usagetap.Messages, 0},
	} {
		stream := usagetap.NewEventStream()
		stream.Feed(usageBedrockChunk(fmt.Sprintf(`{"type":"message_start","message":{"model":%q,"usage":{"input_tokens":1076,"cache_read_input_tokens":0,"cache_creation_input_tokens":0,"output_tokens":1,"service_tier":"standard"}}}`, tc.model)))
		stream.Feed(usageBedrockChunk(`{"type":"message_delta","usage":{"output_tokens":18}}`))
		o := usagetap.ObservedUsage{Protocol: tc.protocol, Usage: stream.Finish(true)}
		rec := requesthistory.Record{Outcome: "complete", Status: 200, Path: "/model/arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/example/invoke-with-response-stream", Usage: &o}
		finalizeWith(&rec, route, catalog)
		m := rec.Money
		if tc.want == 0 {
			if m.Amount != nil {
				t.Errorf("%s %q: unexpected price %+v", tc.protocol, tc.model, m)
			}
		} else if m.Kind != "estimated" || m.Amount == nil || *m.Amount != tc.want || m.Source != "models.dev/amazon-bedrock" || m.Rate == nil || m.Rate.Model != tc.model {
			t.Errorf("%s %q: want %d micros, got %+v", tc.protocol, tc.model, tc.want, m)
		}
	}
}

// Bedrock's Responses endpoint repeats the inference profile the caller named,
// so each profile keeps its own price. Cache writes always bill for 30 minutes
// there, which is the catalog's write rate.
func TestMoneyModelsDevBedrockResponses(t *testing.T) {
	const tiered = `"tiers":[{"input":0.2,"output":0.75,"cache_read":0.02,"cache_write":0.25,"tier":{"type":"context","size":272000}}]`
	catalog := proxyCatalog(t, `{"amazon-bedrock":{"models":{
		"global.openai.gpt-6-luna":{"cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125,`+tiered+`}},
		"us.openai.gpt-6-luna":{"cost":{"input":0.11,"output":0.55,"cache_read":0.011,"cache_write":0.1375}}
	}}}`)
	route := providerplan.Route{Name: "work", Account: "prod", Upstream: "https://bedrock-runtime.us-west-2.amazonaws.com", Billing: "pay_as_you_go"}
	for _, tc := range []struct {
		name, model, tier          string
		input, cached, write, want int64
	}{
		{"global profile", "global.openai.gpt-6-luna", "default", 100_000, 0, 0, 10_500},
		{"US profile", "us.openai.gpt-6-luna", "default", 100_000, 0, 0, 11_550},
		{"cache read", "global.openai.gpt-6-luna", "default", 100_000, 60_000, 0, 5_100},
		{"cache write", "global.openai.gpt-6-luna", "default", 100_000, 60_000, 30_000, 5_850},
		{"long context", "global.openai.gpt-6-luna", "default", 300_000, 200_000, 50_000, 27_250},
		{"faster tier has no catalog price", "global.openai.gpt-6-luna", "ultrafast", 100_000, 0, 0, 0},
		{"unlisted model", "openai.gpt-6-luna", "default", 100_000, 0, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parser := usagetap.New(usagetap.Responses, usagetap.JSON)
			parser.Feed([]byte(fmt.Sprintf(`{"object":"response","status":"completed","model":%q,"service_tier":%q,"usage":{"input_tokens":%d,"input_tokens_details":{"cached_tokens":%d,"cache_write_tokens":%d},"output_tokens":1000,"output_tokens_details":{"reasoning_tokens":0},"total_tokens":%d}}`,
				tc.model, tc.tier, tc.input, tc.cached, tc.write, tc.input+1000)))
			o := usagetap.ObservedUsage{Protocol: usagetap.Responses, Usage: parser.Finish(true)}
			rec := requesthistory.Record{Outcome: "complete", Status: 200, Path: "/openai/v1/responses", Usage: &o}
			finalizeWith(&rec, route, catalog)
			m := rec.Money
			if tc.want == 0 {
				if m.Kind != "unpriced" || m.Amount != nil {
					t.Fatalf("unexpected price %+v", m)
				}
				return
			}
			if m.Kind != "estimated" || m.Amount == nil || *m.Amount != tc.want || m.Source != "models.dev/amazon-bedrock" || m.Rate == nil || m.Rate.Model != tc.model {
				t.Fatalf("want %d micros, got %+v (usage %+v)", tc.want, m, o.Usage)
			}
		})
	}
}

func TestMoneyModelsDevProviderIdentity(t *testing.T) {
	catalog := proxyCatalog(t, `{"independent":{"api":"https://independent.example/v1","models":{"fixture":{}}},"anthropic":{"models":{}}}`)
	for _, test := range []struct{ upstream, account, want string }{
		{"https://api.anthropic.com", "", "anthropic"},
		{"https://api.anthropic.com/v1/", "", "anthropic"},
		{"https://api.venice.ai/api/v1", "", "venice"},
		{"https://OPENROUTER.ai:443/api/v1/", "", "openrouter"},
		{"https://opencode.ai/zen/go", "", "opencode-go"},
		{"https://opencode.ai/inference/go/v1", "", "opencode-go"},
		{"https://cli-chat-proxy.grok.com/v1", "work", "xai"},
		{"https://cli-chat-proxy.grok.com/v1", "", ""},
		{"https://generativelanguage.googleapis.com/v1beta", "", "google"},
		{"https://chatgpt.com/backend-api/codex", "family", "openai"},
		{"https://daily-cloudcode-pa.googleapis.com", "agy", "google"},
		{"https://daily-cloudcode-pa.googleapis.com", "", ""},
		{"https://chatgpt.com/backend-api/codex", "", ""},
		{"https://independent.example/v1", "", "independent"},
		{"https://bedrock-runtime.us-west-2.amazonaws.com", "aws", "amazon-bedrock"},
		{"https://BEDROCK-RUNTIME.ap-southeast-2.amazonaws.com:443/", "aws", "amazon-bedrock"},
		{"https://bedrock-runtime.us-west-2.amazonaws.com", "", ""},
		{"https://bedrock-runtime.us-west-2.amazonaws.com/v1", "aws", ""},
		{"https://bedrock-runtime.us-west-2.amazonaws.com:8443", "aws", ""},
		{"https://bedrock-runtime.us-west-2.amazonaws.com.attacker.example", "aws", ""},
		{"https://bedrock-runtime.us-west-2.s3.amazonaws.com", "aws", ""},
		{"https://bedrock-runtime.amazonaws.com", "aws", ""},
		{"https://api.anthropic.com.attacker.example", "", ""},
		{"https://api.anthropic.com?key=x", "", ""},
		{"http://api.anthropic.com", "", ""},
	} {
		got := catalogProvider(providerplan.Route{Name: "anthropic", Upstream: test.upstream, Account: test.account}, catalog)
		if got != test.want {
			t.Errorf("%s: %q, want %q", test.upstream, got, test.want)
		}
	}
	// Only built-in profile metadata is fixed. The same custom endpoint
	// must follow the active catalog, not a previous lookup.
	other := proxyCatalog(t, `{"changed":{"api":"https://independent.example/v1","models":{"fixture":{}}}}`)
	if got := catalogProvider(providerplan.Route{Upstream: "https://independent.example/v1"}, other); got != "changed" {
		t.Fatalf("stale catalog provider: %q", got)
	}
}

func TestMoneyModelsDevRefreshCancellationAndOffline(t *testing.T) {
	t.Setenv("TERM_LLM_OFFLINE", "")
	started := make(chan struct{})
	canceled := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	catalog := modelsdev.NewClient("", server.Client())
	catalog.Endpoint = server.URL
	stop := pricing.StartRefresh(context.Background(), catalog)
	<-started
	stop()
	<-canceled
	t.Setenv("TERM_LLM_OFFLINE", "1")
	// A canceled parent is not needed in offline mode; the worker never starts.
	stop = pricing.StartRefresh(context.Background(), catalog)
	stop()
}
