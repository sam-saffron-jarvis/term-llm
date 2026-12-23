package cachewarm

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/usage"
)

const opus = "claude-opus-5-6" // per million: input 4, read 0.20, write 5, output 20

// Prices must not come from a developer's cache.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "cachewarm-test-*")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_CACHE_HOME", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

func near(got, want float64) bool { return math.Abs(got-want) < 1e-9 }

func card(input, read, write, output float64) *usage.ModelPricing {
	return &usage.ModelPricing{InputCostPerToken: input / 1e6, CacheReadInputTokenCost: read / 1e6, CacheCreationInputTokenCost: write / 1e6, OutputCostPerToken: output / 1e6}
}

func TestBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		prices     *usage.ModelPricing
		next       core.Usage
		spent      float64
		cost, miss float64
		stop       bool
	}{
		"first request pays off":       {card(4, .2, 5, 20), core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}, 0, .096, .384, false},
		"the total counts":             {card(4, .2, 5, 20), core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}, .288, .096, .384, true},
		"equality stops":               {card(1, .5, 0, 1), core.Usage{CachedInputTokens: 10_000}, 0, .005, .005, true},
		"just below":                   {card(1, .4999, 0, 1), core.Usage{CachedInputTokens: 10_000}, 0, .004999, .005001, false},
		"no floor for tiny amounts":    {card(.0001, .00001, 0, 0), core.Usage{CachedInputTokens: 5_000}, 0, 5e-8, 4.5e-7, false},
		"a large tail":                 {card(4, .2, 5, 20), core.Usage{CachedInputTokens: 10_000, InputTokens: 90_000}, 0, .362, .048, true},
		"output":                       {card(1, .1, 0, 100), core.Usage{CachedInputTokens: 1_000, OutputTokens: 9}, 0, .001, .0009, true},
		"input without a write tariff": {card(2, .2, 0, 8), core.Usage{CachedInputTokens: 10_000, CacheWriteTokens: 1_000}, 0, .004, .018, false},
		"a repeated write is no gain":  {card(4, .2, 5, 20), core.Usage{CachedInputTokens: 50_000, CacheWriteTokens: 50_000}, 0, .26, .24, true},
	} {
		t.Run(name, func(t *testing.T) {
			b := budget{prices: tc.prices, next: tc.next, spent: tc.spent}
			if cost, miss := b.cost(tc.next), b.miss(); !near(cost, tc.cost) || !near(miss, tc.miss) || b.exhausted() != tc.stop {
				t.Errorf("cost %v, miss %v, stop %v; want %v, %v, %v", cost, miss, b.exhausted(), tc.cost, tc.miss, tc.stop)
			}
		})
	}
	if b := (budget{next: core.Usage{InputTokens: 1e9}, spent: 1e9}); b.exhausted() || b.miss() != 0 {
		t.Error("unknown prices stopped the keepalive")
	}
}

// Haiku 5.5 charges five times as much for a prompt above 100k tokens. The
// tier follows each request, never their sum.
func TestBudgetPricesEachRequestInItsTier(t *testing.T) {
	prices := localPrices(0, "claude-haiku-5-5")
	if prices == nil {
		t.Fatal("no bundled price")
	}
	b := budget{prices: prices, next: core.Usage{CachedInputTokens: 100_000}}
	for range 3 {
		b.observe(b.next, true, 0)
	}
	if !near(b.spent, .003) || !near(b.miss(), .0115) {
		t.Errorf("standard: spent %v, miss %v", b.spent, b.miss())
	}
	b = budget{prices: prices, next: core.Usage{CachedInputTokens: 100_001}}
	if cost := b.cost(b.next); !near(cost, .00500005) || !near(b.miss(), .057500575) {
		t.Errorf("long: cost %v, miss %v", cost, b.miss())
	}
}

func TestLocalPrices(t *testing.T) {
	for name, tc := range map[string]struct {
		models []string
		input  float64
	}{
		"wire model first":      {[]string{opus, "claude-haiku-5-5"}, 4},
		"then the account's":    {[]string{"unheard-of", "claude-sonnet-5-6"}, 2},
		"unknown":               {[]string{"unheard-of", ""}, 0},
		"current model, Luna 6": {[]string{"gpt-6-luna"}, .1},
	} {
		p := localPrices(16, tc.models...)
		if (p == nil) != (tc.input == 0) || p != nil && !near(p.InputCostPerToken*1e6, tc.input) {
			t.Errorf("%s: %+v, want input %v", name, p, tc.input)
		}
	}
}

// A similar name says nothing about the price: Spark has none.
func TestLocalPricesIgnoreSimilarModels(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "term-llm")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	const rate = `{"input_cost_per_token": 1e-6, "output_cost_per_token": 1e-5, "cache_read_input_token_cost": 1e-7}`
	if err := os.WriteFile(filepath.Join(dir, "pricing.json"), []byte(`{"gpt-5.3-codex": `+rate+`, "openai/only-listed": `+rate+`}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_CACHE_HOME", filepath.Dir(dir))
	original := localPricing
	localPricing = sync.OnceValue(usage.NewPricingFetcher)
	defer func() { localPricing = original }()

	if _, err := localPricing().GetPricingLocal("gpt-5.3-codex-spark"); err != nil {
		t.Fatalf("the general lookup no longer guesses: %v", err)
	}
	if p := localPrices(16, "gpt-5.3-codex-spark"); p != nil {
		t.Errorf("Spark is priced as %+v", p)
	}
	if p := localPrices(16, "only-listed"); p == nil || !near(p.InputCostPerToken, 1e-6) {
		t.Errorf("a listed model is priced as %+v", p)
	}
}

// Reading price files can outlast the tools or the cache.
func TestRechecksAfterASlowPriceLookup(t *testing.T) {
	for name, tc := range map[string]struct {
		lookup, tool time.Duration
		sent         int
	}{
		"in time":                {maxLate, time.Hour, 3},
		"too late":               {maxLate + time.Second, time.Hour, 0},
		"tools finish meanwhile": {10 * time.Second, interval + 5*time.Second, 0},
	} {
		t.Run(name, func(t *testing.T) {
			b := &batch{t: t, lookup: func(int, ...string) *usage.ModelPricing {
				time.Sleep(tc.lookup)
				return card(4, .2, 5, 20)
			}, expect: core.Usage{CachedInputTokens: 100_000}}
			b.run(sleep(tc.tool))
			if len(b.sent) != tc.sent || len(b.records.entries) != tc.sent || (b.records.saves > 0) != (tc.sent > 0) {
				t.Errorf("sent %v, recorded %v, saved %d times; want %d requests", b.sent, b.records.entries, b.records.saves, tc.sent)
			}
		})
	}
}

// Failing to read the totals must not reset them.
func TestUnreadableStatsAreNotReplaced(t *testing.T) {
	for name, records := range map[string]fakeRecords{
		"failed read": {stats: []byte(`{"session_id":"chat","requests":7}`), loadErr: errors.New("database is locked")},
		"corrupt":     {stats: []byte(`{"session_id":"chat","requests":7`)},
	} {
		b := &batch{t: t, records: records}
		b.run(sleep(interval + time.Minute))
		if len(b.sent) != 1 || b.records.saves != 0 || string(b.records.stats) != string(records.stats) {
			t.Errorf("%s: sent %d, saved %d times: %s", name, len(b.sent), b.records.saves, b.records.stats)
		}
		if stats, err := LoadStats(core.SessionRecords{Store: &b.records}, "chat"); err == nil || stats.Requests != 0 {
			t.Errorf("%s: loaded %+v, %v", name, stats, err)
		}
	}
}

func (b *batch) stats(t *testing.T) Stats {
	t.Helper()
	stats, err := LoadStats(core.SessionRecords{Store: &b.records}, "chat")
	if err != nil {
		t.Error(err)
	}
	return stats
}

func TestStopsBeforeTheRequestsCostAsMuchAsAMiss(t *testing.T) {
	expect := core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}
	for name, tc := range map[string]struct {
		model   string
		expect  core.Usage
		used    []core.Usage // the last repeats
		want    int
		reason  Stop
		spent   float64
		unknown int
	}{
		"example":         {opus, expect, []core.Usage{expect}, 3, StopBudget, .288, 0},
		"all cached":      {opus, core.Usage{CachedInputTokens: 100_000}, []core.Usage{{CachedInputTokens: 100_000}}, 6, StopLimit, .12, 0},
		"never worth it":  {opus, core.Usage{CachedInputTokens: 10_000, InputTokens: 90_000}, nil, 0, StopBudget, 0, 0},
		"rewrites half":   {opus, core.Usage{CachedInputTokens: 100_000}, []core.Usage{{CachedInputTokens: 60_000, CacheWriteTokens: 40_000}}, 1, StopBudget, .212, 0},
		"rewrites once":   {opus, core.Usage{CachedInputTokens: 100_000}, []core.Usage{{CachedInputTokens: 90_000, CacheWriteTokens: 10_000}, {CachedInputTokens: 100_000}}, 6, StopLimit, .068 + 5*.02, 0},
		"unexpected tail": {opus, core.Usage{CachedInputTokens: 100_000}, []core.Usage{{CachedInputTokens: 55_000, InputTokens: 45_000}}, 1, StopBudget, .191, 0},
		"generates more":  {opus, core.Usage{CachedInputTokens: 100_000, OutputTokens: 16}, []core.Usage{{CachedInputTokens: 100_000, OutputTokens: 8_000}}, 2, StopBudget, .36, 0},
		"unknown prices":  {"wire", core.Usage{CachedInputTokens: 10_000, InputTokens: 90_000}, []core.Usage{{CachedInputTokens: 60_000, InputTokens: 40_000}}, 6, StopLimit, 0, 6},
	} {
		t.Run(name, func(t *testing.T) {
			b := &batch{t: t, model: tc.model, expect: tc.expect, requests: 6, respond: func(_ context.Context, request int) (core.Usage, error) {
				return tc.used[min(request, len(tc.used))-1], nil
			}}
			b.run(sleep(10 * time.Hour))
			last := b.stats(t).Last
			if last == nil || len(b.sent) != tc.want || last.Requests != tc.want || last.Stopped != tc.reason || !near(last.SpentUSD, tc.spent) || last.Unpriced != tc.unknown {
				t.Errorf("sent %d, recorded %+v", len(b.sent), last)
			}
			if tc.unknown > 0 && last.MissUSD != 0 {
				t.Errorf("made up a price: %+v", last)
			}
		})
	}
}

// Every tool batch has its own budget and its own limit.
func TestBudgetStartsOverWithEachBatch(t *testing.T) {
	b := &batch{t: t, model: opus, expect: core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}, requests: 6}
	b.respond = func(context.Context, int) (core.Usage, error) { return b.expect, nil }
	for range 2 {
		b.turn = nil
		b.run(sleep(10 * time.Hour))
	}
	if stats := b.stats(t); len(b.sent) != 6 || stats.Requests != 6 || !near(stats.SpentUSD, .576) || stats.Last.Requests != 3 {
		t.Errorf("sent %d, recorded %+v", len(b.sent), stats)
	}
}

func TestStatsSayWhyABatchStopped(t *testing.T) {
	for want, respond := range map[Stop]func(context.Context, int) (core.Usage, error){
		StopTools: func(ctx context.Context, _ int) (core.Usage, error) { <-ctx.Done(); return core.Usage{}, ctx.Err() },
		StopMiss: func(context.Context, int) (core.Usage, error) {
			return core.Usage{InputTokens: 100_000}, nil
		},
		StopFailed: func(context.Context, int) (core.Usage, error) { return core.Usage{}, errors.New("status 500") },
	} {
		b := &batch{t: t, model: opus, expect: core.Usage{CachedInputTokens: 100_000}, respond: respond}
		b.run(sleep(interval + time.Second))
		last := b.stats(t).Last
		if last == nil || last.Stopped != want || last.Requests != 1 || !near(last.MissUSD, .48) || last.Ended.IsZero() {
			t.Errorf("%s: %+v", want, last)
		} else if unknown := want != StopMiss; (last.Unpriced == 1) != unknown || (last.SpentUSD == 0) != unknown {
			t.Errorf("%s: a request without usage must count as unpriced: %+v", want, last)
		}
	}
}

// A short wait costs no storage and must not hide what the last long one did.
func TestStatsKeepTheLastBatchThatDidSomething(t *testing.T) {
	b := &batch{t: t, model: opus, expect: core.Usage{CachedInputTokens: 100_000}}
	b.run(sleep(interval + time.Minute))
	saved := string(b.records.stats)
	saves := b.records.saves
	b.turn = nil
	b.run(sleep(time.Minute))
	if saves == 0 || b.records.saves != saves || string(b.records.stats) != saved {
		t.Errorf("a short wait changed the record: %d saves, then %d", saves, b.records.saves)
	}
}

func TestBranchesDoNotInheritStats(t *testing.T) {
	record, _ := json.Marshal(Stats{SessionID: "parent", Requests: 3, Last: &Batch{Requests: 3}})
	records := core.SessionRecords{Store: &fakeRecords{stats: record}}
	if stats, err := LoadStats(records, "branch"); err != nil || stats.Requests != 0 || stats.Last != nil || stats.SessionID != "branch" {
		t.Errorf("branch shows %+v", stats)
	}
	if stats, _ := LoadStats(records, "parent"); stats.Requests != 3 {
		t.Errorf("parent shows %+v", stats)
	}
}

func TestTrackerShowsTheRunningBatch(t *testing.T) {
	b := &batch{t: t, model: opus, expect: core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}, requests: 6}
	b.respond = func(context.Context, int) (core.Usage, error) {
		if current := b.tracker.Current("chat"); !current.Due.IsZero() {
			t.Errorf("a request is due during a request: %+v", current)
		}
		return b.expect, nil
	}
	b.run(func(ctx context.Context) {
		start := b.begin.Round(0)
		current := b.tracker.Current("chat")
		if current == nil || current.Requests != 0 || current.MaxRequests != 6 || !current.Due.Equal(start.Add(interval)) || !near(current.MissUSD, .384) || current.Stopped != "" {
			t.Errorf("before the first request: %+v", current)
		}
		if b.tracker.Current("other") != nil || b.tracker.Current("") != nil {
			t.Error("another session sees the batch")
		}
		answered := core.BeginHumanWait(ctx)
		if current := b.tracker.Current("chat"); !current.Asking || !current.Due.IsZero() {
			t.Errorf("while asking: %+v", current)
		}
		answered()
		time.Sleep(interval + time.Second)
		if current := b.tracker.Current("chat"); current.Requests != 1 || !near(current.SpentUSD, .096) || !current.Due.Equal(start.Add(2*interval)) {
			t.Errorf("after one request: %+v", current)
		}
		time.Sleep(10 * interval)
		if current := b.tracker.Current("chat"); current.Stopped != StopBudget || !current.Due.IsZero() || current.Requests != 3 {
			t.Errorf("after the last request: %+v", current)
		}
	})
	if b.tracker.Current("chat") != nil {
		t.Error("the batch outlived its tools")
	}
}

func TestTrackerKnowsBeforehandThatNothingWillBeSent(t *testing.T) {
	b := &batch{t: t, model: opus, expect: core.Usage{CachedInputTokens: 10_000, InputTokens: 90_000}}
	b.run(func(context.Context) {
		if current := b.tracker.Current("chat"); current.Stopped != StopBudget || !current.Due.IsZero() {
			t.Errorf("current = %+v", current)
		}
	})
	if b.records.saves != 0 {
		t.Error("looking at a short wait saved it")
	}
}

func TestAnOldBatchDoesNotHideANewOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var tracker Tracker
		older, newer := &Turn{sessionID: "a"}, &Turn{sessionID: "b", prices: func() *usage.ModelPricing { return nil }}
		tracker.start(older)
		tracker.start(newer)
		tracker.stop(older)
		if tracker.Current("b") == nil {
			t.Error("lost the running batch")
		}
	})
}
