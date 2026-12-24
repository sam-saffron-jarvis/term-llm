package serve

import (
	"encoding/json"
	"math"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/sessioncost"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelsdev"
	"github.com/term-llm/term-llm/internal/session"
)

// A model_map alias is a perfectly good label, but not a catalog key. In older
// sessions the resolved inference profile survives only in the provider name.
func TestChatStatsBedrockAlias(t *testing.T) {
	cache := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", cache)
	if err := os.Mkdir(filepath.Join(cache, "term-llm"), 0o700); err != nil {
		t.Fatal(err)
	}
	const catalog = `{"version":1,"fetched_at":"2026-01-01T00:00:00Z","catalog":{
		"amazon-bedrock":{"models":{
			"global.openai.gpt-6.2-sol":{"cost":{"input":2,"cache_read":0.1,"cache_write":2.5,"output":10,
				"tiers":[{"input":4,"cache_read":0.2,"cache_write":5,"output":15,"tier":{"type":"context","size":272000}}]}},
			"us.openai.gpt-6.2-sol":{"cost":{"input":2.2,"cache_read":0.11,"cache_write":2.75,"output":11}}
		}}
	}}`
	if err := os.WriteFile(filepath.Join(cache, "term-llm", modelsdev.CacheFile), []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	srv := &serveServer{store: store}
	add := func(id, parent string, calls int, u core.Usage) {
		t.Helper()
		s := &session.Session{ID: id, ParentID: parent, IsSubagent: parent != "", Model: "sol", ProviderKey: "bedrock",
			Provider: "Bedrock (global.openai.gpt-6.2-sol, us-west-2)", LLMTurns: calls, InputTokens: u.InputTokens,
			CachedInputTokens: u.CachedInputTokens, CacheWriteTokens: u.CacheWriteTokens, OutputTokens: u.OutputTokens}
		if err := store.Create(ctx, s); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordModelUsage(ctx, id, session.NewModelUsage(s.Model, session.ModelUsageMain, u, calls, 0)); err != nil {
			t.Fatal(err)
		}
	}
	add("root", "", 222, core.Usage{InputTokens: 444, CachedInputTokens: 29_000_000, CacheWriteTokens: 534_100, OutputTokens: 70_000})
	add("child", "root", 231, core.Usage{InputTokens: 462, CachedInputTokens: 10_100_000, CacheWriteTokens: 335_500, OutputTokens: 102_700})

	rr := httptest.NewRecorder()
	srv.handleSessionStats(rr, httptest.NewRequest("GET", "/v1/sessions/root/stats", nil), "root")
	var stats serveStatsResponse
	if err := json.Unmarshal(rr.Body.Bytes(), &stats); err != nil || rr.Code != 200 {
		t.Fatalf("stats: %d %s (%v)", rr.Code, rr.Body, err)
	}
	children, err := srv.projectSessionChildren(ctx, "root")
	if err != nil || len(children.Items) != 1 || children.Items[0].Model != "sol" {
		t.Fatalf("children: %+v, %v", children, err)
	}
	check := func(label string, got *float64, want float64) {
		t.Helper()
		if got == nil {
			t.Errorf("%s: unpriced, want %f", label, want)
		} else if math.Abs(*got-want) > 1e-8 {
			t.Errorf("%s: %f, want %f", label, *got, want)
		}
	}
	// Global, not US: the region in the provider label is the signing region.
	// Use base rates, not the long-context tier on the sum of 453 requests.
	check("model", modelUsageStatsRow(t, stats.Models, "sol").CostUSD, 4.936138)
	check("child", children.Items[0].CostUSD, 2.876674)
	check("total", stats.CostUSD, 7.812812)
	rr = httptest.NewRecorder()
	srv.handleSessionByID(rr, httptest.NewRequest("GET", "/v1/sessions/root/cost", nil))
	var cost sessioncost.Report
	if err := json.Unmarshal(rr.Body.Bytes(), &cost); err != nil || rr.Code != 200 {
		t.Fatalf("cost: %d %s (%v)", rr.Code, rr.Body, err)
	}
	check("API equivalent", cost.Total.APIValue.USD, 7.812812)
	check("metered", cost.Total.Spend.USD, 7.812812)
	if cost.Total.Spend.ReportedUSD != 0 || cost.Total.Spend.Partial || cost.Total.APIValue.Partial {
		t.Fatalf("want estimated list price for both calls, not a receipt: %+v", cost.Total)
	}

	// New requests with the same alias but a different profile must retain
	// their own rate even as the UI continues to group them together.
	entries, err := store.ListModelUsage(ctx, "root")
	if err != nil || len(entries) != 1 {
		t.Fatalf("root: %+v, %v", entries, err)
	}
	entries[0].Billing.PriceModel = "amazon-bedrock/global.openai.gpt-6.2-sol"
	other := session.ModelUsage{Kind: session.ModelUsageMain, Model: "sol", InputTokens: 1_000_000,
		Billing: core.UsageBilling{PriceModel: "amazon-bedrock/us.openai.gpt-6.2-sol"}}
	var out serveStatsResponse
	appendDurableModelStats(&out, append(entries, other), webSessionMetrics{})
	check("combined alias", modelUsageStatsRow(t, out.Models, "sol").CostUSD, 4.936138+2.20)
}
