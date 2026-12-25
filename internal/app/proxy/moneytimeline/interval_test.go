package moneytimeline

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/pricing"
	"github.com/term-llm/term-llm/internal/app/proxy/usagetap"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

var intervalStart = time.Date(2026, 12, 22, 6, 0, 0, 0, time.UTC)

// Prices per million tokens: 4 in, 20 out, 0.20 read, 5 and 8 written.
var testCard = pricing.MoneyRate{
	Provider: "p", Model: "claude", Tier: "standard", Currency: "USD", Source: "fixture", AsOf: "2026-10-01",
	Input: new(int64(4_000_000)), Output: new(int64(20_000_000)), CacheRead: new(int64(200_000)),
	CacheWrite: new(int64(5_000_000)), CacheWrite1h: new(int64(8_000_000)),
}

// call is one completion in a test, a number of seconds into the interval.
type call struct {
	at, took                    int
	client, provider, model     string
	input, read, w5, w1h, out   int64
	thinking                    int64
	sent                        int64  // four bytes per token if zero
	connection                  string // a WebSocket, which leaves sent unknown
	finish                      string
	protocol                    usagetap.Protocol
	plan, noRequest, noLifetime bool
	metaOnlyLifetime            bool
	edit                        func(*MoneyRecord)
}

func intervalFixture(t *testing.T) *sql.DB {
	t.Helper()
	db := rollupFixture(t)
	execRollup(t, db, `CREATE TABLE requests(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT UNIQUE NOT NULL,started INTEGER NOT NULL,caller TEXT NOT NULL,route TEXT NOT NULL,data TEXT NOT NULL);
 CREATE INDEX requests_time ON requests(started,seq);`)
	return db
}

func insertCall(t *testing.T, db *sql.DB, id string, c call) {
	t.Helper()
	if c.client == "" {
		c.client = "laptop"
	}
	if c.provider == "" {
		c.provider = "p"
	}
	if c.model == "" {
		c.model = "claude"
	}
	if c.protocol == "" {
		c.protocol = usagetap.Messages
	}
	if c.took == 0 {
		c.took = 2
	}
	if c.sent == 0 {
		c.sent = 4 * (c.input + c.read + c.w5 + c.w1h)
	}
	if c.connection != "" {
		c.sent = -1
	}
	at := intervalStart.Add(time.Duration(c.at) * time.Second)
	usage := &usagetap.ObservedUsage{Protocol: c.protocol, Usage: usagetap.Usage{
		Input: c.input, CachedInput: c.read, CacheWrite: c.w5 + c.w1h, CacheWrite1h: &c.w1h, Output: c.out,
		Reasoning: c.thinking, Model: c.model, Tier: "standard", Source: usagetap.Reported, Turns: 1,
	}}
	if c.noLifetime || c.metaOnlyLifetime {
		usage.Usage.CacheWrite1h = nil
	}
	if c.protocol != usagetap.Messages {
		usage.Usage.Input += c.read + c.w5 // these protocols count cached input twice
		usage.Usage.CacheWrite1h = nil
		if c.w5 == 0 {
			usage.Usage.CacheWrite = -1
		}
	}
	card := testCard
	card.Provider, card.Model = c.provider, c.model
	in := pricing.InputFromUsage(pricing.MoneyInput{Billing: "pay_as_you_go", Provider: c.provider}, *usage)
	money := pricing.CalculateMoney(in, []pricing.MoneyRate{card})
	if c.plan {
		in.Billing = "plan"
		money = pricing.CalculateMoney(in, []pricing.MoneyRate{card})
	}
	rec := MoneyRecord{Started: at, DeviceID: c.client, Device: c.client, Provider: c.provider, Money: money, Usage: usage}
	if c.edit != nil {
		c.edit(&rec)
	}
	data, err := json.Marshal(rec)
	must.NoErr(t, err)
	execRollup(t, db, "INSERT INTO money_history VALUES(?,?,?,?,?)", id, at.UnixMilli(), c.client, c.provider, string(data))
	if c.noRequest {
		return
	}
	detail := map[string]any{
		"caller_id": c.client, "provider": c.provider, "outcome": "complete", "sent": c.sent, "websocket_connection_id": c.connection,
		"first_byte_ms": 500, "total_ms": c.took * 1000, "usage": rec.Usage,
		"response_meta": usagetap.ResponseMetadata{State: "observed", Finish: c.finish},
	}
	if c.metaOnlyLifetime {
		detail["response_meta"] = usagetap.ResponseMetadata{State: "observed", CacheWrite5m: &c.w5, CacheWrite1h: &c.w1h}
	}
	raw, err := json.Marshal(detail)
	must.NoErr(t, err)
	execRollup(t, db, "INSERT INTO requests(id,started,caller,route,data) VALUES(?,?,?,?,?)", id, at.UnixMilli(), c.client, c.provider, string(raw))
}

func readTestInterval(t *testing.T, db *sql.DB, scope Scope) Interval {
	t.Helper()
	out, err := ReadInterval(t.Context(), db, IntervalQuery{Start: intervalStart, End: intervalStart.Add(time.Hour), Step: time.Minute, Currency: "USD", Scope: scope})
	must.NoErr(t, err)
	return out
}

// A bar and its explanation must never disagree about what was spent.
func TestIntervalReconcilesWithItsBar(t *testing.T) {
	db := intervalFixture(t)
	start := time.Date(2026, 10, 30, 0, 0, 0, 0, time.UTC)
	rng := rand.New(rand.NewPCG(3, 9))
	for i := range 400 {
		insertRollup(t, db, fmt.Sprintf("%04d", i), start.UnixMilli()+rng.Int64N(2*86_400_000), rng.IntN(60))
	}
	execRollup(t, db, "INSERT INTO money_history VALUES('bad',?,'c','r','{')", start.UnixMilli()+5)
	for _, scope := range []Scope{nil, {"provider": "p1"}, {"client": "d1\x00tag1"}, {"model": "model:m2", "provider": "p0"}} {
		sel := Selection{Range: "custom", From: "2026-10-30", To: "2026-10-31"}
		chart, err := sel.Calendar(time.Date(2026, 11, 3, 0, 0, 0, 0, time.UTC), time.UTC)
		must.NoErr(t, err)
		if chart, err = Read(t.Context(), db, chart, "total", scope); err != nil {
			t.Fatal(err)
		}
		for _, bucket := range chart.Buckets {
			for _, currency := range []string{"USD", "AUD", "EUR"} {
				got, err := ReadInterval(t.Context(), db, IntervalQuery{Start: bucket.Start, End: bucket.End, Step: 30 * time.Minute, Currency: currency, Scope: scope})
				must.NoErr(t, err)
				var want int64
				for _, series := range bucket.Series {
					for _, cost := range series.Costs {
						if cost.Currency == currency {
							want += cost.Micros
						}
					}
				}
				var lines, bins int64
				for _, line := range got.Lines {
					lines += line.Micros
					for _, bin := range line.Bins {
						bins += bin.Input + bin.Output + bin.CacheRead + bin.NewContext + bin.Rewritten + bin.Whole
					}
				}
				if got.Total.Micros != want || lines != want || bins != want {
					t.Errorf("%v %s %s: total %d, lines %d, bins %d, bar %d", scope, bucket.Label, currency, got.Total.Micros, lines, bins, want)
				}
			}
		}
	}
}

func TestIntervalItemizesFrozenCosts(t *testing.T) {
	spend := func(tokens, micros, rate int64) IntervalSpend {
		return IntervalSpend{Tokens: tokens, Micros: micros, Rate: &rate}
	}
	for _, tc := range []struct {
		name  string
		calls []call
		want  func(*IntervalSummary)
	}{
		{"every kind of token", []call{{input: 1000, read: 50_000, w5: 2000, w1h: 3000, out: 400, thinking: 100}}, func(s *IntervalSummary) {
			s.Micros = 4000 + 10_000 + 10_000 + 24_000 + 8000
			s.Parts.Input, s.Parts.CacheRead = spend(1000, 4000, 4_000_000), spend(50_000, 10_000, 200_000)
			s.Parts.CacheWrite5m, s.Parts.CacheWrite1h = spend(2000, 10_000, 5_000_000), spend(3000, 24_000, 8_000_000)
			s.Parts.Output, s.Parts.Thinking = spend(400, 8000, 20_000_000), IntervalSpend{Tokens: 100, Micros: 2000}
		}},
		{"plan estimates", []call{{plan: true, read: 50_000}}, func(s *IntervalSummary) {
			s.Micros, s.Parts.CacheRead = 10_000, spend(50_000, 10_000, 200_000)
		}},
		// Priced before lifetimes were known, so the 1h writes cost the ordinary rate.
		{"lifetimes known only afterwards", []call{{metaOnlyLifetime: true, w1h: 3000}}, func(s *IntervalSummary) {
			s.Micros, s.Parts.CacheWrite1h = 15_000, spend(3000, 15_000, 5_000_000)
		}},
		{"unknown lifetimes", []call{{noLifetime: true, w5: 3000}}, func(s *IntervalSummary) {
			s.Micros, s.Parts.CacheWrite = 15_000, spend(3000, 15_000, 5_000_000)
		}},
		{"two prices for one kind", []call{{metaOnlyLifetime: true, w1h: 1000}, {at: 5, w1h: 1000}}, func(s *IntervalSummary) {
			s.Completions, s.Micros = 2, 13_000
			s.Parts.CacheWrite1h = IntervalSpend{Tokens: 2000, Micros: 13_000, MixedRates: true}
		}},
		{"charges stay whole", []call{{input: 1000, edit: func(r *MoneyRecord) {
			r.Money = pricing.Money{Billing: "pay_as_you_go", Kind: "charged", Amount: new(int64(777)), Currency: "USD", Source: "invoice", AsOf: "2026-10-01"}
		}}}, func(s *IntervalSummary) {
			s.Micros, s.Parts.WholeMicros, s.Parts.Input = 777, 777, IntervalSpend{Tokens: 1000, Unpriced: 1000}
		}},
		// A split that does not add up to what was stored would be a guess.
		{"unreproducible amounts stay whole", []call{{input: 1000, edit: func(r *MoneyRecord) { *r.Money.Amount++ }}}, func(s *IntervalSummary) {
			s.Micros, s.Parts.WholeMicros, s.Parts.Input = 4001, 4001, IntervalSpend{Tokens: 1000, Unpriced: 1000}
		}},
		{"no price", []call{{input: 1000, edit: func(r *MoneyRecord) { r.Money = pricing.Money{Billing: "pay_as_you_go", Kind: "unpriced"} }}}, func(s *IntervalSummary) {
			s.Unpriced, s.Parts.Input = 1, IntervalSpend{Tokens: 1000, Unpriced: 1000}
		}},
		{"another currency", []call{{input: 1000, edit: func(r *MoneyRecord) { r.Money.Currency = "AUD" }}}, func(s *IntervalSummary) {
			s.OtherCurrency, s.Parts.Input = 1, IntervalSpend{Tokens: 1000, Unpriced: 1000}
		}},
		{"local models are free", []call{{input: 1000, edit: func(r *MoneyRecord) { r.Money = pricing.Money{Billing: "local", Kind: "none"} }}}, func(s *IntervalSummary) {
			s.Parts.Input = IntervalSpend{Tokens: 1000, Unpriced: 1000}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := intervalFixture(t)
			for i, c := range tc.calls {
				insertCall(t, db, fmt.Sprint(i), c)
			}
			want := IntervalSummary{Completions: 1}
			tc.want(&want)
			got := readTestInterval(t, db, nil).Total
			// Only the parts under test need their listed prices spelled out.
			for _, part := range reflect.ValueOf(&got.Parts).Elem().Fields() {
				if spend, ok := part.Interface().(IntervalSpend); ok && spend.Tokens == 0 {
					part.SetZero()
				}
			}
			if !reflect.DeepEqual(got, want) {
				g, _ := json.Marshal(got)
				w, _ := json.Marshal(want)
				t.Errorf("got  %s\nwant %s", g, w)
			}
		})
	}
}

func TestIntervalListsThePriceOfUnusedWrites(t *testing.T) {
	for _, metaOnly := range []bool{false, true} {
		db := intervalFixture(t)
		insertCall(t, db, "a", call{w5: 3000, metaOnlyLifetime: metaOnly})
		long := readTestInterval(t, db, nil).Lines[0].Parts.CacheWrite1h
		if long.Rate == nil || *long.Rate != 8_000_000 || long.Tokens != 0 {
			t.Errorf("one-hour writes = %+v, want no tokens at the listed price", long)
		}
	}
}

func TestIntervalFollowsConversations(t *testing.T) {
	type link struct {
		conversation int // 0 when not followed
		did          Did
		repeated     int64
	}
	const responses = usagetap.Responses
	for _, tc := range []struct {
		name    string
		calls   []call
		want    []link // of the completions inside the interval
		resumed bool
		bands   IntervalRewrites
	}{
		{"reads what the last one cached", []call{
			{at: 0, w5: 20_000, out: 500},
			{at: 10, read: 20_000, w5: 1000, out: 500},
			{at: 20, read: 21_000, w5: 1000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidOutput, 0}}, false, IntervalRewrites{}},
		{"writes it again while still cached", []call{
			{at: 0, w5: 20_000, out: 500},
			{at: 10, read: 20_000, w5: 1000, out: 500},
			{at: 100, w5: 22_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidRewrite, 21_000}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 21_000, AddedMicros: 100_800, Unexpired: 1}}},
		{"writes it again after a short cache expired", []call{
			{at: 0, w5: 20_000, out: 500},
			{at: 10, read: 20_000, w5: 1000, out: 500},
			{at: 600, read: 5000, w5: 17_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidRewrite, 16_000}}, false,
			IntervalRewrites{Under1h: RewriteBand{Count: 1, Tokens: 16_000, AddedMicros: 76_800}}},
		{"should have kept a one-hour cache", []call{
			{at: 0, w1h: 20_000, out: 500},
			{at: 10, read: 20_000, w1h: 1000, out: 500},
			{at: 600, w1h: 22_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidRewrite, 21_000}}, false,
			IntervalRewrites{Under1h: RewriteBand{Count: 1, Tokens: 21_000, AddedMicros: 163_800, Unexpired: 1}}},
		{"resumes from before the interval", []call{
			{at: -7200, w5: 50_000, out: 500},
			{at: 60, w5: 52_000, out: 500},
		}, []link{{1, DidRewrite, 50_000}}, true,
			IntervalRewrites{Over1h: RewriteBand{Count: 1, Tokens: 50_000, AddedMicros: 240_000}}},
		{"continues from before the interval", []call{
			{at: -60, w5: 50_000, out: 500},
			{at: 60, read: 50_000, w5: 100, out: 500},
		}, []link{{1, DidRead, 0}}, true, IntervalRewrites{}},
		{"recognizes a small context for an hour", []call{
			{at: -7200, w5: 20_000, out: 500},
			{at: -7190, read: 20_000, w5: 1000, out: 500},
			{at: 60, w5: 22_000, out: 500},
		}, []link{{1, DidStart, 0}}, false, IntervalRewrites{}},
		{"forgets a conversation after a day", []call{
			{at: -86_380, w5: 50_000, out: 500},
			{at: 60, w5: 52_000, out: 500},
		}, []link{{1, DidStart, 0}}, false, IntervalRewrites{}},
		{"loses thinking and rewords the end", []call{
			{at: 0, w5: 100_000, out: 9000, thinking: 8500},
			{at: 10, w5: 97_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidRewrite, 97_000}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 97_000, AddedMicros: 465_600, Unexpired: 1}}},
		{"drops images from a context too large to be new", []call{
			{at: 0, w5: 200_000, sent: 4_000_000, out: 500},
			{at: 10, w5: 120_000, out: 500},
			{at: 20, w5: 59_000, out: 500}, // could be new
		}, []link{{1, DidStart, 0}, {1, DidRewrite, 120_000}, {2, DidStart, 0}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 120_000, AddedMicros: 576_000, Unexpired: 1}}},
		{"cannot be another conversation of a very different size", []call{
			{at: 0, w5: 300_000, out: 500},
			{at: 10, w5: 149_000, out: 500},
			{at: 20, w5: 400_000, out: 500},
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {3, DidStart, 0}}, false, IntervalRewrites{}},
		{"prefers the conversation with the same kind of text", []call{
			{at: 0, took: 60, w5: 150_000, out: 500},
			{at: 10, took: 60, w5: 151_000, sent: 1_000_000, out: 500},
			{at: 100, w5: 151_500, out: 500},
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {1, DidRewrite, 150_000}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 150_000, AddedMicros: 720_000, Unexpired: 1}}},
		{"prefers the conversation whose cache was read", []call{
			{at: 0, w5: 50_000, out: 500},
			{at: 5, w5: 60_000, sent: 420_000, out: 500},
			{at: 10, read: 50_000, w5: 11_000, sent: 427_000, out: 500},
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {1, DidWrite, 0}}, false, IntervalRewrites{}},
		{"does not mistake a large context for one of another size", []call{
			{at: 0, w5: 70_000, out: 500},
			{at: 10, w5: 65_000, out: 500},                // shrank
			{at: 20, w5: 96_000, out: 500},                // grew
			{at: 30, w5: 71_000, sent: 500_000, out: 500}, // other text
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {3, DidStart, 0}, {4, DidStart, 0}}, false, IntervalRewrites{}},
		{"needs more than the size of a small context", []call{
			{at: 0, w5: 20_000, out: 500},
			{at: 10, w5: 21_000, out: 500}, // nothing shows that the first was cached
			{at: 20, read: 21_000, w5: 100, out: 500},
			{at: 30, w5: 21_500, out: 500}, // smaller than what it would continue
			{at: 60, w5: 25_000, out: 500}, // too late to have grown so much
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {2, DidOutput, 0}, {3, DidStart, 0}, {4, DidStart, 0}}, false, IntervalRewrites{}},
		{"cannot tell tiny contexts apart", []call{
			{at: 0, w5: 5000, out: 500},
			{at: 5, read: 5000, w5: 1000, out: 500},
			{at: 10, w5: 7000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {2, DidStart, 0}}, false, IntervalRewrites{}},
		{"keeps clients, models and concurrent calls apart", []call{
			{at: 0, took: 60, w5: 20_000},
			{at: 10, read: 20_000, w5: 100}, // the first has not finished
			{at: 90, client: "phone", read: 20_000, w5: 100},
			{at: 91, model: "haiku", read: 20_000, w5: 100},
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {3, DidStart, 0}, {4, DidStart, 0}}, false, IntervalRewrites{}},
		{"does not trace partial usage or missing requests", []call{
			{at: 1, w5: 20_000, edit: func(r *MoneyRecord) { r.Usage.Usage.Source = usagetap.Partial }},
			{at: 2, w5: 20_000, noRequest: true},
		}, []link{{0, DidWrite, 0}, {0, DidWrite, 0}}, false, IntervalRewrites{}},

		// From here on the provider caches everything and only reports reads.
		{"reads back roughly what was sent", []call{
			{at: 0, protocol: responses, input: 20_000, out: 500},
			{at: 10, protocol: responses, read: 19_840, input: 1700, out: 500},
			{at: 20, protocol: responses, read: 21_900, input: 600, out: 500}, // with the output
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidOutput, 0}}, false, IntervalRewrites{}},
		{"reads nothing back", []call{
			{at: 0, protocol: responses, input: 20_000, out: 500},
			{at: 10, protocol: responses, read: 19_840, input: 1700, out: 500},
			{at: 20, protocol: responses, input: 22_500, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidOutput, 0}, {1, DidRewrite, 21_540}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 21_540, AddedMicros: 81_852, Unexpired: 1}}},
		{"reads only the shared start of every request", []call{
			{at: 0, protocol: responses, connection: "a", input: 100_000, out: 500},
			{at: 400, protocol: responses, connection: "b", read: 8000, input: 94_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidRewrite, 92_000}}, false,
			IntervalRewrites{Under1h: RewriteBand{Count: 1, Tokens: 92_000, AddedMicros: 349_600}}},
		{"reads what others have in common", []call{
			{at: 0, protocol: responses, input: 20_000, out: 500},
			{at: 10, protocol: responses, read: 5000, input: 40_000, out: 500},
			{at: 20, protocol: responses, read: 90_000, input: 500, out: 500},
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {3, DidStart, 0}}, false, IntervalRewrites{}},
		{"knows only the size of a small context on a new connection", []call{
			{at: 0, protocol: responses, connection: "a", input: 1500, out: 50},
			{at: 5, protocol: responses, connection: "a", input: 9000, out: 50},  // too little lost to matter
			{at: 10, protocol: responses, connection: "b", input: 9500, out: 50}, // nothing was ever reused
			{at: 15, protocol: responses, connection: "b", read: 9500, input: 500, out: 50},
			{at: 25, protocol: responses, connection: "c", input: 10_500, out: 50}, // soon enough
			{at: 60, protocol: responses, connection: "d", input: 11_000, out: 50}, // too late
		}, []link{{1, DidStart, 0}, {1, DidInput, 0}, {2, DidStart, 0}, {2, DidInput, 0}, {2, DidRewrite, 10_000}, {3, DidStart, 0}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 10_000, AddedMicros: 38_000, Unexpired: 1}}},
		{"adds more than it reads back", []call{
			{at: 0, protocol: responses, input: 20_000, out: 500},
			{at: 10, protocol: responses, read: 20_000, input: 60_000, out: 500},
		}, []link{{1, DidStart, 0}, {1, DidInput, 0}}, false, IntervalRewrites{}},
		{"stays on its connection", []call{
			{at: 0, protocol: responses, connection: "a", input: 3000, out: 50},
			{at: 1, protocol: responses, connection: "b", input: 3000, out: 50},
			{at: 5, protocol: responses, connection: "a", input: 90_000, out: 50},          // no size would tell
			{at: 9, protocol: responses, connection: "a", read: 1500, input: 500, out: 50}, // cleared
		}, []link{{1, DidStart, 0}, {2, DidStart, 0}, {1, DidRewrite, 3000}, {3, DidStart, 0}}, false,
			IntervalRewrites{Under5m: RewriteBand{Count: 1, Tokens: 3000, AddedMicros: 11_400, Unexpired: 1}}},
		{"has no cache to lose", []call{
			{at: 0, protocol: responses, input: 100_000},
			{at: 10, protocol: responses, input: 101_000},
			{at: 11, protocol: responses, model: "other", input: 100, read: 100},
		}, []link{{0, DidInput, 0}, {0, DidInput, 0}, {1, DidStart, 0}}, false, IntervalRewrites{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := intervalFixture(t)
			for i, c := range tc.calls {
				insertCall(t, db, fmt.Sprintf("%02d", i), c)
			}
			query := IntervalQuery{Start: intervalStart, End: intervalStart.Add(time.Hour), Step: time.Minute, Currency: "USD"}
			tx, err := db.Begin()
			must.NoErr(t, err)
			defer tx.Rollback()
			list, _, err := intervalCompletions(t.Context(), tx, query)
			must.NoErr(t, err)
			earlier, err := earlierCompletions(t.Context(), tx, query.Start, list)
			must.NoErr(t, err)
			found := follow(earlier, list)
			number := map[*conversation]int{}
			for i, v := range found {
				number[v] = i + 1
				if v.resumed != tc.resumed {
					t.Errorf("conversation %d resumed = %v", i+1, v.resumed)
				}
			}
			var got []link
			for _, c := range list {
				got = append(got, link{number[c.conversation], c.did(), c.repeated()})
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("links = %+v\nwant    %+v", got, tc.want)
			}
			var bands IntervalRewrites
			for _, line := range summarizeInterval(query, list, found, nil).Lines {
				if line.Rewrites != (IntervalRewrites{}) {
					bands = line.Rewrites
				}
			}
			if bands != tc.bands {
				t.Errorf("rewrites = %+v\nwant       %+v", bands, tc.bands)
			}
		})
	}
}

func TestIntervalFollowsAutomaticCaches(t *testing.T) {
	for _, protocol := range []usagetap.Protocol{usagetap.Responses, usagetap.ChatCompletions, usagetap.Gemini} {
		db := intervalFixture(t)
		insertCall(t, db, "a", call{at: 0, protocol: protocol, input: 50_000, out: 100})
		insertCall(t, db, "b", call{at: 10, protocol: protocol, read: 49_900, input: 1100, out: 100})
		insertCall(t, db, "c", call{at: 20, protocol: protocol, input: 52_000, out: 100})
		line := readTestInterval(t, db, nil).Lines[0]
		if line.Conversations != 1 || line.Started != 1 || line.Rewrites.Under5m.Count != 1 || line.Parts.Resent.Tokens != 51_000 {
			t.Errorf("%s: %d conversations, %d started, rewrites %+v", protocol, line.Conversations, line.Started, line.Rewrites)
		}
	}
}

// Providers that don't report cache writes charge for lost context as input.
func TestIntervalSplitsRepeatedContext(t *testing.T) {
	db := intervalFixture(t)
	insertCall(t, db, "a", call{at: 0, protocol: usagetap.Responses, input: 50_000})
	insertCall(t, db, "b", call{at: 10, protocol: usagetap.Responses, read: 50_000, input: 1000})
	insertCall(t, db, "c", call{at: 70, protocol: usagetap.Responses, read: 1000, input: 51_000})
	insertCall(t, db, "d", call{at: 130, protocol: usagetap.Responses, input: 10_000, w5: 45_000})
	got := readTestInterval(t, db, nil)
	line := got.Lines[0]
	want := IntervalParts{
		Input:        IntervalSpend{Tokens: 112_000, Micros: 448_000, Rate: testCard.Input},
		Output:       IntervalSpend{Rate: testCard.Output},
		CacheRead:    IntervalSpend{Tokens: 51_000, Micros: 10_200, Rate: testCard.CacheRead},
		CacheWrite5m: IntervalSpend{Rate: testCard.CacheWrite},
		CacheWrite1h: IntervalSpend{Rate: testCard.CacheWrite1h},
		CacheWrite:   IntervalSpend{Tokens: 45_000, Micros: 225_000, Rate: testCard.CacheWrite},
		Rewritten:    IntervalSpend{Tokens: 45_000, Micros: 225_000},
		Resent:       IntervalSpend{Tokens: 50_000 + 7000, Micros: 200_000 + 28_000},
	}
	if !reflect.DeepEqual(line.Parts, want) {
		g, _ := json.Marshal(line.Parts)
		w, _ := json.Marshal(want)
		t.Errorf("parts %s\nwant  %s", g, w)
	}
	if got.Heaviest[0].Rewritten != 52_000 || got.Conversations[0].Rewrites != 2 {
		t.Errorf("heaviest %+v of %d rewrites", got.Heaviest[0], got.Conversations[0].Rewrites)
	}
	// A bin never counts the same cost as both input and rewritten.
	if want := (IntervalBin{Index: 1, Completions: 1, Input: 4000, CacheRead: 200, Rewritten: 200_000}); line.Bins[1] != want {
		t.Errorf("bin = %+v, want %+v", line.Bins[1], want)
	}
}

// The cost of a lost cache is only a minimum if some of it had no price.
func TestIntervalCountsUnpricedRewrites(t *testing.T) {
	db := intervalFixture(t)
	unpriced := func(r *MoneyRecord) { r.Money = pricing.Money{Billing: "pay_as_you_go", Kind: "unpriced"} }
	insertCall(t, db, "a", call{at: 0, protocol: usagetap.Responses, input: 50_000})
	insertCall(t, db, "b", call{at: 10, protocol: usagetap.Responses, read: 50_000, input: 1000})
	insertCall(t, db, "c", call{at: 20, protocol: usagetap.Responses, input: 52_000})
	insertCall(t, db, "d", call{at: 30, protocol: usagetap.Responses, input: 53_000, edit: unpriced})
	line := readTestInterval(t, db, nil).Lines[0]
	if want := (RewriteBand{Count: 2, Tokens: 103_000, AddedMicros: 193_800, Unpriced: 1, Unexpired: 2}); line.Rewrites.Under5m != want {
		t.Errorf("rewrites %+v, want %+v", line.Rewrites.Under5m, want)
	}
	if want := (IntervalSpend{Tokens: 103_000, Unpriced: 52_000, Micros: 204_000}); !reflect.DeepEqual(line.Parts.Resent, want) {
		t.Errorf("resent %+v, want %+v", line.Parts.Resent, want)
	}
	if input := line.Parts.Input; input.Tokens != 156_000 || input.Unpriced != 53_000 || input.Micros != 412_000 {
		t.Errorf("input %+v", input)
	}
}

func TestIntervalSummarizesLines(t *testing.T) {
	db := intervalFixture(t)
	insertCall(t, db, "a", call{at: 0, took: 2, w5: 20_000, out: 300, finish: "tool_use"})
	insertCall(t, db, "b", call{at: 61, took: 3, read: 20_000, w5: 1000, out: 600, finish: "tool_use"})
	insertCall(t, db, "c", call{at: 65, took: 4, read: 21_000, w5: 1000, out: 20, finish: "end_turn"})
	insertCall(t, db, "gemini", call{at: 70, provider: "g", model: "gemini", protocol: usagetap.Gemini, input: 100, finish: "STOP"})
	insertCall(t, db, "old1", call{at: 80, provider: "g", model: "gemini", protocol: usagetap.Gemini, input: 100, noRequest: true})
	insertCall(t, db, "old2", call{at: 81, provider: "g", model: "gemini", protocol: usagetap.Gemini, input: 100, noRequest: true})
	insertCall(t, db, "error", call{at: 90, provider: "g", edit: func(r *MoneyRecord) { r.Usage, r.Money = nil, pricing.Money{Billing: "plan", Kind: "unmeasured"} }})
	got := readTestInterval(t, db, nil)
	if len(got.Lines) != 2 || got.Lines[0].Model != "claude" || got.Total.Completions != 6 {
		t.Fatalf("lines = %+v", got.Lines)
	}
	if want := []ProviderCount{{"g", 1}}; !reflect.DeepEqual(got.OtherRequests, want) {
		t.Errorf("other requests = %v, want %v", got.OtherRequests, want)
	}
	claude, gemini := got.Lines[0], got.Lines[1]
	if claude.CalledTools != 2 || claude.Finished != 1 || claude.Conversations != 1 || claude.Traced != 3 || !claude.ReportsWrites {
		t.Errorf("claude = %+v", claude)
	}
	if claude.Started != 1 || claude.StartedTokens != 20_000 {
		t.Errorf("%d conversations started with %d tokens", claude.Started, claude.StartedTokens)
	}
	if claude.MedianContext != 21_000 || *claude.MedianFirstByteMS != 500 || *claude.MedianTokensPerSecond != 240 {
		t.Errorf("medians = %d %d %d", claude.MedianContext, *claude.MedianFirstByteMS, *claude.MedianTokensPerSecond)
	}
	if len(claude.Bins) != 2 || claude.Bins[1].Index != 1 || claude.Bins[1].Completions != 2 || claude.Bins[1].NewContext != 10_000 {
		t.Errorf("bins = %+v", claude.Bins)
	}
	// Gemini says STOP even when it calls a tool.
	if gemini.Finished != 0 || gemini.ReportsWrites || gemini.Traced != 0 || gemini.Completions != 3 {
		t.Errorf("gemini = %+v", gemini)
	}
	if gemini.MedianFirstByteMS != nil {
		t.Errorf("first byte = %d ms from one of three completions", *gemini.MedianFirstByteMS)
	}
	if first := got.Heaviest[0]; first.Did != DidStart || first.Conversation != 1 || first.Line != 0 || first.DurationMS != 2000 {
		t.Errorf("heaviest = %+v", first)
	}
	if scoped := readTestInterval(t, db, Scope{"provider": "g"}); len(scoped.Lines) != 1 || len(scoped.Conversations) != 0 {
		t.Errorf("scoped = %+v", scoped)
	}
}

func TestIntervalCountsWhatItCannotTrace(t *testing.T) {
	db := intervalFixture(t)
	partial := func(r *MoneyRecord) { r.Usage.Usage.Source = usagetap.Partial }
	insertCall(t, db, "traced", call{at: 0, w5: 100})
	insertCall(t, db, "old", call{at: 1, w5: 100, noRequest: true})
	insertCall(t, db, "stopped", call{at: 2, w5: 100, edit: partial})
	insertCall(t, db, "stopped too", call{at: 3, protocol: usagetap.Gemini, input: 100, edit: partial})
	insertCall(t, db, "no cache", call{at: 4, protocol: usagetap.TypeSafeSystemOne, input: 100})
	insertCall(t, db, "never read", call{at: 5, protocol: usagetap.ChatCompletions, input: 100})
	insertCall(t, db, "no tokens", call{at: 6, protocol: usagetap.ExaSearch, edit: func(r *MoneyRecord) {
		r.Usage.Usage = usagetap.Usage{Input: -1, CachedInput: -1, CacheWrite: -1, Output: -1, Reasoning: -1, Total: -1, Source: usagetap.Unknown}
		r.Money = pricing.Money{Billing: "pay_as_you_go", Kind: "estimated", Amount: new(int64(700)), Currency: "USD", Source: "fixture", AsOf: "2026-10-01"}
	}})
	got := readTestInterval(t, db, nil)
	if got.Total.Completions != 7 || got.Undetailed != 1 || got.Unfinished != 2 || got.Uncached != 3 {
		t.Errorf("of %d completions %d undetailed, %d unfinished, %d uncached", got.Total.Completions, got.Undetailed, got.Unfinished, got.Uncached)
	}
}

func TestIntervalBoundsConversations(t *testing.T) {
	db := intervalFixture(t)
	for i := range maxConversations + 3 {
		insertCall(t, db, fmt.Sprintf("%03d", i), call{at: i, client: fmt.Sprint("client", i), w5: int64(100_000 - i*1000)})
	}
	got := readTestInterval(t, db, nil)
	if len(got.Conversations) != maxConversations || got.Conversations[0].Micros != 500_000 {
		t.Fatalf("%d conversations, first costs %d", len(got.Conversations), got.Conversations[0].Micros)
	}
	want := MoreConversations{Conversations: 3, ConversationSummary: ConversationSummary{Completions: 3, Micros: (60_000 + 59_000 + 58_000) * 5}}
	if got.More == nil || *got.More != want {
		t.Errorf("more = %+v, want %+v", got.More, want)
	}
	if got.Lines[0].Conversations != maxConversations+3 {
		t.Errorf("line counts %d conversations", got.Lines[0].Conversations)
	}
}

func TestIntervalCancelled(t *testing.T) {
	db := intervalFixture(t)
	insertCall(t, db, "a", call{w5: 10})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadInterval(ctx, db, IntervalQuery{Start: intervalStart, End: intervalStart.Add(time.Hour), Step: time.Minute, Currency: "USD"}); !errors.Is(err, ctx.Err()) {
		t.Errorf("error = %v, want %v", err, ctx.Err())
	}
}

func TestParseIntervalQuery(t *testing.T) {
	const valid = "start=2026-12-22T17%3A00%3A00%2B11%3A00&end=2026-12-22T18%3A00%3A00%2B11%3A00&grain=hour&currency=USD"
	parse := func(raw string) (IntervalQuery, error) {
		query, err := url.ParseQuery(raw)
		must.NoErr(t, err)
		return ParseIntervalQuery(query)
	}
	got, err := parse(valid + "&scope_client=a%00b&scope_model=")
	must.NoErr(t, err)
	if !got.Start.Equal(intervalStart) || got.End.Sub(got.Start) != time.Hour || got.Step != time.Minute || !reflect.DeepEqual(got.Scope, Scope{"client": "a\x00b", "model": ""}) {
		t.Errorf("query = %+v", got)
	}
	for name, raw := range map[string]string{
		"missing":         strings.Replace(valid, "currency=USD", "", 1),
		"repeated":        valid + "&grain=day",
		"repeated scope":  valid + "&scope_client=a&scope_client=a",
		"not a time":      strings.Replace(valid, "start=2026", "start=soon", 1),
		"backwards":       strings.Replace(valid, "18%3A00", "16%3A00", 1),
		"too long":        strings.Replace(valid, "end=2026-12-22", "end=2026-12-31", 1),
		"unknown grain":   strings.Replace(valid, "grain=hour", "grain=month", 1),
		"not a currency":  strings.Replace(valid, "USD", "usd", 1),
		"empty parameter": strings.Replace(valid, "USD", "", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if got, err := parse(raw); err == nil {
				t.Errorf("accepted %+v", got)
			}
		})
	}
}
