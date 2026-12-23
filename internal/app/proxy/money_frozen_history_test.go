package proxy

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/costs"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
)

func TestMoneyPlanAPIEquivalentHistoryFrozenWithoutRepricing(t *testing.T) {
	s := testService(t)
	route := Route{Name: "family", Billing: "plan", Upstream: "https://api.anthropic.com", Account: "claude"}
	o := ObservedUsage{Protocol: usagetap.Messages, Usage: usagetap.Usage{Model: "claude-opus-5", Tier: "standard", Input: 1000, Output: 200, CachedInput: 100, CacheWrite: 0, Source: usagetap.Reported, Turns: 1}}
	now := time.Now()
	rec := Record{ID: "frozen-plan-api-equivalent", Started: now.UnixMilli(), Outcome: "unknown", Route: route.Name}
	if err := s.store.start(context.Background(), &rec); err != nil {
		t.Fatal(err)
	}
	rec.Outcome, rec.Usage = "complete", &o
	s.finalizeMoney(&rec, route)
	if err := s.store.finish(rec); err != nil {
		t.Fatal(err)
	}
	var original string
	if err := s.store.db.QueryRow("SELECT data FROM money_history WHERE request_id=?", rec.ID).Scan(&original); err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal([]byte(original), &fields); err != nil {
		t.Fatal(err)
	}
	var moneyFields map[string]json.RawMessage
	if err := json.Unmarshal(fields["Money"], &moneyFields); err != nil || moneyFields["api_equivalent"] == nil || moneyFields["amount_micros"] != nil {
		t.Fatalf("incorrect persisted JSON contract: %s, %v", original, err)
	}
	// Change today's rates, delete technical history, then summarize durable rows.
	settings, _ := json.Marshal(MoneySettings{Rates: []MoneyRate{{Provider: route.Name, Model: o.Usage.Model, Tier: o.Usage.Tier, Currency: "EUR", Source: "later price", AsOf: "2026-11-16", Input: moneyPtr(99000000), Output: moneyPtr(99000000)}}})
	if _, err := s.store.db.Exec("UPDATE money_settings SET data=? WHERE id=1", string(settings)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.store.db.Exec("DELETE FROM requests"); err != nil {
		t.Fatal(err)
	}
	if err := s.store.reconcileMoneyHistory(context.Background(), 0, now.Add(time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	var after string
	if err := s.store.db.QueryRow("SELECT data FROM money_history WHERE request_id=?", rec.ID).Scan(&after); err != nil || after != original {
		t.Fatalf("historical JSON was rewritten: %v\n%s\n%s", err, original, after)
	}
	var row MoneyRecord
	if err := json.Unmarshal([]byte(after), &row); err != nil {
		t.Fatal(err)
	}
	e := row.Money.APIEquivalent
	if e == nil || e.Model != "claude-opus-5" || e.Amount == nil || *e.Amount != 10050 || e.AsOf != "2026-09-14" || e.Rate == nil || *e.Rate.Input != 5000000 || e.Rate.CacheWrite != nil {
		t.Fatalf("public comparison not frozen: %+v", e)
	}
	loaded, err := s.store.loadMoneySettings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	summary, err := costs.BuildMoneySummary(now.Add(time.Second), loaded, []MoneyRecord{row})
	if err != nil || len(summary.Month.Totals) != 0 || len(summary.Month.APIEquivalentTotals) != 1 || summary.Month.APIEquivalentTotals[0].Total != 10050 || summary.Month.APIEquivalentTotals[0].Currency != "USD" {
		t.Fatalf("history repriced or counted as spending: %+v, %v", summary, err)
	}
	// Old snapshots remain byte-compatible and do not gain today's API prices.
	old := `{"billing":"plan","kind":"included"}`
	var legacy Money
	if err := json.Unmarshal([]byte(old), &legacy); err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(legacy)
	if err != nil || string(encoded) != old || legacy.APIEquivalent != nil {
		t.Fatalf("legacy money changed: %s, %v", encoded, err)
	}
}
