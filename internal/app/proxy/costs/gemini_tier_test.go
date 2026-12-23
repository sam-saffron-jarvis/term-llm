package costs

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/app/proxy/requesthistory"
	"github.com/term-llm/term-llm/internal/app/proxy/requestmeta"
)

const geminiRoot = "https://generativelanguage.googleapis.com/v1beta"

// geminiExchange records a streamed generateContent request whose response used
// 800k fresh and 200k cached input tokens and 60k output and 40k thinking tokens.
func geminiExchange(t *testing.T, route providerplan.Route, model, requested, served string, at time.Time) *requesthistory.Record {
	t.Helper()
	body, tier := `{"contents":[]}`, ""
	if requested != "" {
		body = `{"contents":[],"serviceTier":"` + requested + `"}`
	}
	if served != "" {
		tier = `,"serviceTier":"` + served + `"`
	}
	path := "/models/" + model + ":streamGenerateContent"
	req := httptest.NewRequest("POST", route.Upstream+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	o := requestmeta.New(req.Body, req.Context(), req.Method, req.URL.Path, path, "gemini", route.Upstream, req.Header, req.ContentLength)
	if _, err := io.Copy(io.Discard, o); err != nil {
		t.Fatal(err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	meta := o.Finalize()
	rec := &requesthistory.Record{Started: at.UnixMilli(), Outcome: "complete", Status: http.StatusOK, RequestMeta: &meta}
	resp := &http.Response{Request: req, StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(
		`data: {"modelVersion":"` + model + `","usageMetadata":{"promptTokenCount":1000000,"cachedContentTokenCount":200000,"candidatesTokenCount":60000,"thoughtsTokenCount":40000,"totalTokenCount":1100000` + tier + `}}` + "\n\n"))}
	ObserveResponseUsage(route, resp, rec)
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Fatal(err)
	}
	return rec
}

func TestMoneyGeminiServiceTiers(t *testing.T) {
	const hydrogen, standard, flex, priority = "gemini-4-hydrogen", 1_965_000, 982_500, 3_537_000
	catalog := proxyCatalog(t, `{"google":{"models":{"gemini-4-hydrogen":{"cost":{"input":1.5,"output":7.5,"cache_read":0.075}},"gemini-3.5-flash":{"cost":{"input":1.5,"output":9,"cache_read":0.15}}}}}`)
	before := time.Date(2026, time.December, 23, 0, 0, 0, 0, time.UTC)
	paidWrites := time.Date(2027, time.January, 12, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name, model, requested, served string
		at                             time.Time
		kind                           string
		want                           int64
		source, reason                 string
	}{
		{"standard", hydrogen, "", "standard", before, "estimated", standard, "models.dev/google", ""},
		{"standard, unreported", hydrogen, "", "", before, "estimated", standard, "models.dev/google", ""},
		{"flex", hydrogen, "flex", "flex", before, "estimated", flex, "— Flex", ""},
		{"priority", hydrogen, "priority", "priority", before, "estimated", priority, "— Priority", ""},
		{"priority downgraded", hydrogen, "priority", "standard", before, "estimated", standard, "models.dev/google", ""},
		{"flex unsupported", hydrogen, "flex", "standard", before, "estimated", standard, "models.dev/google", ""},
		{"flex, unreported", hydrogen, "flex", "", before, "estimated", flex, "— Flex", "requested Flex rates"},
		{"priority, unreported", hydrogen, "priority", "", before, "estimated_floor", standard, "models.dev/google", "lower bound uses Standard rates"},
		{"cache writes not counted", hydrogen, "flex", "flex", paidWrites, "estimated_floor", flex, "— Flex", "cache-write"},
		{"unknown tier", hydrogen, "", "contributor", before, "unpriced", 0, "", "does not price this service tier"},
		{"no published rate", "gemini-3.5-flash", "flex", "flex", before, "unpriced", 0, "", `"gemini-3.5-flash" and service tier "flex"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, billing := range []string{"pay_as_you_go", "plan"} {
				route := providerplan.Route{Name: "gemini", Upstream: geminiRoot, Billing: billing}
				rec := geminiExchange(t, route, tc.model, tc.requested, tc.served, tc.at)
				finalizeWith(rec, route, catalog)
				if rec.Usage.Usage.Tier != tc.served || rec.RequestMeta.ServiceTier != tc.requested {
					t.Errorf("recorded tiers: requested %q, served %q", rec.RequestMeta.ServiceTier, rec.Usage.Usage.Tier)
				}
				got := quotedMoney(*rec.Money)
				if got == nil || got.Kind != tc.kind || !strings.Contains(got.Source, tc.source) || !strings.Contains(got.Reason, tc.reason) {
					t.Fatalf("%s: %+v", billing, got)
				}
				if tc.want == 0 && got.Amount != nil || tc.want != 0 && (got.Amount == nil || *got.Amount != tc.want) {
					t.Errorf("%s: %+v, want %d", billing, got, tc.want)
				}
			}
		})
	}
}

func TestMoneyGeminiOwnerCardsKeepMatching(t *testing.T) {
	at := time.Date(2026, time.December, 23, 0, 0, 0, 0, time.UTC)
	card := func(tier string, micros int64) pricing.MoneyRate {
		return pricing.MoneyRate{Provider: "gemini", Model: "gemini-4-hydrogen", Tier: tier, Currency: "USD", Source: "owner " + tier, AsOf: "2026-12-01", Input: moneyPtr(micros), Output: moneyPtr(micros), CacheRead: moneyPtr(micros)}
	}
	untiered, named, flex := card("", 1_000_000), card("standard", 2_000_000), card("flex", 3_000_000)
	for _, tc := range []struct {
		name, upstream, requested, served string
		cards                             []pricing.MoneyRate
		source                            string
	}{
		{"untiered card covers reported Standard", geminiRoot, "", "standard", []pricing.MoneyRate{untiered}, "owner "},
		{"Standard card comes first", geminiRoot, "", "standard", []pricing.MoneyRate{untiered, named}, "owner standard"},
		{"Flex card", geminiRoot, "flex", "flex", []pricing.MoneyRate{untiered, flex}, "owner flex"},
		{"Flex card, unreported", geminiRoot, "flex", "", []pricing.MoneyRate{untiered, flex}, "owner flex"},
		{"untiered card isn't for Flex", geminiRoot, "flex", "flex", []pricing.MoneyRate{untiered}, "Bundled Gemini pricing (https://ai.google.dev/gemini-api/docs/pricing) — Flex"},
		{"gateway prices ignore Google's tier", "https://gateway.example/v1beta", "", "priority", []pricing.MoneyRate{untiered}, "owner "},
		{"gateway card for a tier", "https://gateway.example/v1beta", "", "flex", []pricing.MoneyRate{untiered, flex}, "owner flex"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			route := providerplan.Route{Name: "gemini", Upstream: tc.upstream, Billing: "pay_as_you_go"}
			rec := geminiExchange(t, route, "gemini-4-hydrogen", tc.requested, tc.served, at)
			Finalize(rec, route, nil, func() ([]pricing.MoneyRate, error) { return tc.cards, nil })
			if rec.Money.Kind != "estimated" || rec.Money.Source != tc.source {
				t.Fatalf("%+v, want %q", rec.Money, tc.source)
			}
		})
	}
}
