package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/modelsdev"
)

func TestPricingRefreshAPI(t *testing.T) {
	t.Setenv("TERM_LLM_OFFLINE", "")
	var body atomic.Value
	body.Store(`{"anthropic":{"models":{"older":{"cost":{"input":1,"output":2}}}}}`)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body.Load())
	}))
	defer upstream.Close()
	s := testService(t)
	s.pricing = modelsdev.NewClient(t.TempDir(), upstream.Client())
	s.pricing.Endpoint = upstream.URL
	if err := s.pricing.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	cookie, csrf := loginAdmin(t, s)
	price := func() string {
		observed := ObservedUsage{Protocol: usagetap.Messages, Usage: usagetap.Usage{Model: "claude-haiku-5-5", Tier: "standard", Source: usagetap.Reported, Turns: 1, Input: 2, Output: 19, CacheWrite: 36098}}
		rec := Record{Outcome: "complete", Usage: &observed}
		s.finalizeMoney(&rec, Route{Name: "claude", Upstream: "https://api.anthropic.com", Billing: "pay_as_you_go"})
		return rec.Money.Kind
	}
	if got := price(); got != "unpriced" {
		t.Fatalf("model missing from the snapshot was %s", got)
	}

	// The model launches while the snapshot is still well within its TTL.
	body.Store(`{"anthropic":{"models":{"claude-haiku-5-5":{"cost":{"input":0.1,"output":0.5,"cache_read":0.01,"cache_write":0.125}}}}}`)
	if rr := adminRequest(s, "POST", "pricing/refresh", nil, nil, ""); rr.Code != 401 {
		t.Fatalf("unauthenticated refresh: %d", rr.Code)
	}
	if rr := adminRequest(s, "POST", "pricing/refresh", nil, cookie, "wrong"); rr.Code != 403 {
		t.Fatalf("refresh without CSRF: %d", rr.Code)
	}
	if rr := adminRequest(s, "GET", "pricing/refresh", nil, cookie, csrf); rr.Code != 405 {
		t.Fatalf("GET refresh: %d", rr.Code)
	}
	if got := price(); got != "unpriced" {
		t.Fatalf("rejected refresh changed prices: %s", got)
	}
	rr := adminRequest(s, "POST", "pricing/refresh", nil, cookie, csrf)
	var refreshed struct {
		FetchedAt time.Time `json:"fetched_at"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &refreshed); rr.Code != 200 || err != nil || refreshed.FetchedAt.IsZero() {
		t.Fatalf("refresh: %d %s %v", rr.Code, rr.Body, err)
	}
	if got := price(); got != "estimated" {
		t.Fatalf("new model after refresh was %s", got)
	}
	var state struct {
		PricingFetchedAt time.Time `json:"pricing_fetched_at"`
	}
	rr = adminRequest(s, "GET", "state", nil, cookie, csrf)
	if err := json.Unmarshal(rr.Body.Bytes(), &state); err != nil || !state.PricingFetchedAt.Equal(refreshed.FetchedAt) {
		t.Fatalf("state time %v, want %v (%v)", state.PricingFetchedAt, refreshed.FetchedAt, err)
	}

	body.Store("broken")
	if rr := adminRequest(s, "POST", "pricing/refresh", nil, cookie, csrf); rr.Code != 502 {
		t.Fatalf("failed fetch: %d %s", rr.Code, rr.Body)
	}
	if got := price(); got != "estimated" {
		t.Fatalf("failed fetch discarded prices: %s", got)
	}
	t.Setenv("TERM_LLM_OFFLINE", "1")
	if rr := adminRequest(s, "POST", "pricing/refresh", nil, cookie, csrf); rr.Code != 409 {
		t.Fatalf("offline refresh: %d", rr.Code)
	}
}
