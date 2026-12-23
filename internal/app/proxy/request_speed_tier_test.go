package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

func TestRequestSpeedTier(t *testing.T) {
	s := testService(t)
	account := Route{Name: "account", Upstream: "https://chatgpt.com/backend-api/codex", Account: "family", Billing: "plan", Usage: "auto"}
	direct := Route{Name: "direct", Upstream: "https://api.openai.com/v1", Billing: "pay_as_you_go", Usage: "auto"}
	for _, tc := range []struct {
		name                 string
		route                Route
		requested, reported  string
		mutate               func(*Record)
		websocket            bool
		wantTier, wantSource string
	}{
		{name: "ChatGPT uses requested Ultrafast", route: account, requested: "ultrafast", reported: "default", wantTier: "ultrafast", wantSource: "requested"},
		{name: "ChatGPT uses requested alias over auto", route: account, requested: "fast", reported: "auto", wantTier: "priority", wantSource: "requested"},
		{name: "ChatGPT does not infer missing metadata", route: account, reported: "priority", mutate: func(r *Record) { r.RequestMeta = nil }},
		{name: "ChatGPT does not infer missing tier", route: account, reported: "priority"},
		{name: "ChatGPT ignores unobserved metadata", route: account, requested: "ultrafast", reported: "default", mutate: func(r *Record) { r.RequestMeta.State = "partial" }},
		{name: "ChatGPT matched WebSocket turn", route: account, requested: "ultrafast", reported: "default", websocket: true, wantTier: "ultrafast", wantSource: "requested"},
		{name: "direct API downgraded to default", route: direct, requested: "priority", reported: "default"},
		{name: "direct API reported priority", route: direct, reported: "priority", wantTier: "priority", wantSource: "reported"},
		{name: "direct API reported Fast alias", route: direct, reported: "fast", wantTier: "priority", wantSource: "reported"},
		{name: "direct API reported Flex", route: direct, requested: "priority", reported: "flex"},
		{name: "direct API missing response tier", route: direct, requested: "priority"},
		{name: "ambiguous usage", route: account, requested: "priority", reported: "default", mutate: func(r *Record) { r.Usage.Usage.Ambiguous = true }},
		{name: "unknown usage", route: direct, reported: "ultrafast", mutate: func(r *Record) { r.Usage.Usage.Source = usagetap.Unknown }},
		{name: "aggregated turns", route: direct, reported: "ultrafast", mutate: func(r *Record) { r.Usage.Usage.Turns = 2 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const model = "gpt-6.2-sol"
			started := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
			body := fmt.Sprintf(`"model":%q`, model)
			if tc.requested != "" {
				body += fmt.Sprintf(`,"service_tier":%q`, tc.requested)
			}
			response := openAISpeedResponse(model, tc.reported, 10_000, "")
			var rec Record
			if tc.websocket {
				rec = observeSpeedWebSocket(t, tc.route, body, response, started)
			} else {
				rec = observeSpeedHTTP(t, tc.route, body, response, started)
			}
			if rec.Usage == nil || rec.Usage.Usage.Tier != tc.reported {
				t.Fatalf("fixture did not observe the response tier %q: %+v", tc.reported, rec.Usage)
			}
			if tc.mutate != nil {
				tc.mutate(&rec)
			}
			s.finalizeMoney(&rec, tc.route)
			if view := costs.RequestViews([]Record{rec})[0]; view.SpeedTier != tc.wantTier || view.SpeedTierSource != tc.wantSource {
				t.Errorf("speed tier = %q/%q, want %q/%q", view.SpeedTier, view.SpeedTierSource, tc.wantTier, tc.wantSource)
			}
		})
	}
}

func TestRequestSpeedTierHistoryJSON(t *testing.T) {
	s := testService(t)
	// This historical route does not exist in the live config. Reading history
	// must not depend on present-day route lookup, pricing, or model catalog.
	route := Route{Name: "removed", Upstream: "https://chatgpt.com/backend-api/codex", Account: "family", Billing: "plan", Usage: "auto"}
	started := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
	current := observeSpeedHTTP(t, route, `"service_tier":"ultrafast"`, openAISpeedResponse("gpt-6.2-sol", "default", 10_000, ""), started)
	current.ID, current.Route = "historical", route.Name
	s.finalizeMoney(&current, route)
	legacy := current
	legacy.ID, legacy.SpeedTierBasis = "legacy", ""
	for _, record := range []Record{current, legacy} {
		if err := s.store.start(context.Background(), &record); err != nil {
			t.Fatal(err)
		}
		if err := s.store.finish(record); err != nil {
			t.Fatal(err)
		}
	}
	var stored string
	if err := s.store.db.QueryRow(`SELECT data FROM requests WHERE id = ?`, current.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	var persisted map[string]json.RawMessage
	if err := json.Unmarshal([]byte(stored), &persisted); err != nil {
		t.Fatal(err)
	}
	if persisted["speed_tier"] != nil || persisted["speed_tier_source"] != nil || persisted["speed_tier_basis"] == nil {
		t.Fatalf("unexpected persisted speed evidence: %s", stored)
	}
	cookie, csrf := loginAdmin(t, s)
	for _, path := range []string{"requests?page=1", "requests", "requests/export"} {
		t.Run(path, func(t *testing.T) {
			rr := adminRequest(s, "GET", path, nil, cookie, csrf)
			var page struct {
				Requests []map[string]json.RawMessage `json:"requests"`
			}
			if err := json.Unmarshal(rr.Body.Bytes(), &page); err != nil || rr.Code != http.StatusOK || len(page.Requests) != 2 {
				t.Fatalf("history response: %d %s (%v)", rr.Code, rr.Body, err)
			}
			legacy, current := page.Requests[0], page.Requests[1]
			if legacy["speed_tier"] != nil || legacy["speed_tier_source"] != nil {
				t.Errorf("legacy row inferred speed: %s", legacy)
			}
			if string(current["speed_tier"]) != `"ultrafast"` || string(current["speed_tier_source"]) != `"requested"` || current["speed_tier_basis"] != nil {
				t.Errorf("unexpected API speed evidence: %s", current)
			}
		})
	}
}
