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
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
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
	must.NoErr(t, s.pricing.Refresh(context.Background()))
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
	webtest.Status(t, adminRequest(s, "POST", "pricing/refresh", nil, nil, ""), 401, "unauthenticated refresh")
	webtest.Status(t, adminRequest(s, "POST", "pricing/refresh", nil, cookie, "wrong"), 403, "refresh without CSRF")
	webtest.Status(t, adminRequest(s, "GET", "pricing/refresh", nil, cookie, csrf), 405, "GET refresh")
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
	webtest.Status(t, adminRequest(s, "POST", "pricing/refresh", nil, cookie, csrf), 502, "failed fetch")
	if got := price(); got != "estimated" {
		t.Fatalf("failed fetch discarded prices: %s", got)
	}
	t.Setenv("TERM_LLM_OFFLINE", "1")
	webtest.Status(t, adminRequest(s, "POST", "pricing/refresh", nil, cookie, csrf), 409, "offline refresh")
}
