package cachewarm

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/usage"
)

const interval = 270 * time.Second

var hit = core.Usage{InputTokens: 100, CachedInputTokens: 9_000}

type recorded struct {
	session, model string
	usage          core.Usage
}

type fakeRecords struct {
	entries []recorded
	stats   []byte
	saves   int
	loadErr error
}

func (r *fakeRecords) LoadSessionRecord(context.Context, string, string) ([]byte, error) {
	return r.stats, r.loadErr
}

func (r *fakeRecords) SaveSessionRecord(_ context.Context, _, _ string, record []byte) error {
	r.stats = record
	r.saves++
	return nil
}

func (r *fakeRecords) RecordPromptWarm(ctx context.Context, sessionID, model string, usage core.Usage) error {
	r.entries = append(r.entries, recorded{sessionID, model, usage})
	return ctx.Err()
}

type fakeDebug struct{ results []string }

func (d *fakeDebug) LogDiagnostic(name string, fields map[string]any) {
	d.results = append(d.results, fields["result"].(string))
}

// batch runs one tool batch in fake time.
type batch struct {
	t        *testing.T
	settings Settings
	model    string // on the wire; "wire" has no price
	expect   core.Usage
	tracker  Tracker
	lookup   func(output int, models ...string) *usage.ModelPricing
	optIn    bool // the provider leaves it to the user
	requests int  // the provider's default limit
	max      time.Duration
	turn     *Turn
	records  fakeRecords
	debug    fakeDebug
	begin    time.Time
	sent     []time.Duration // when each request went out
	respond  func(ctx context.Context, request int) (core.Usage, error)
	final    bool
	runs     int
}

func (b *batch) run(tool func(ctx context.Context)) {
	b.t.Helper()
	synctest.Test(b.t, func(t *testing.T) {
		if b.turn == nil {
			b.turn = NewTurn(b.settings, &core.Request{SessionID: "chat", Model: "before the switch"}, Host{Provider: "test", Records: &b.records, Debug: &b.debug, Tracker: &b.tracker})
			if b.lookup != nil {
				b.turn.lookup = b.lookup
			}
		}
		b.runs++ // fake time starts over with every synctest.Test
		time.Sleep(time.Duration(b.runs) * 24 * time.Hour)
		b.begin = time.Now()
		if capture := core.PromptWarmCapture(b.turn.Capture(t.Context())); capture != nil {
			capture(core.PromptWarm{Model: cmp.Or(b.model, "wire"), Expect: b.expect, Started: b.begin, Interval: interval, MaxInterval: b.max, DefaultOn: !b.optIn, DefaultMaxRequests: b.requests, Send: func(ctx context.Context) (core.Usage, error) {
				b.sent = append(b.sent, time.Since(b.begin))
				if b.respond == nil {
					return hit, nil
				}
				return b.respond(ctx, len(b.sent))
			}})
		}
		ctx, stop := b.turn.Start(t.Context(), "selected", !b.final)
		tool(ctx)
		stop()
		sent := len(b.sent)
		time.Sleep(time.Hour)
		if len(b.sent) != sent {
			t.Error("a request was sent after the tools finished")
		}
	})
}

func (b *batch) wantSent(want ...time.Duration) {
	b.t.Helper()
	if !slices.Equal(b.sent, want) {
		b.t.Errorf("requests sent at %v, want %v", b.sent, want)
	}
}

func sleep(d time.Duration) func(context.Context) { return func(context.Context) { time.Sleep(d) } }

func TestWarmsAtMostThreeTimesWhileToolsRun(t *testing.T) {
	for name, tc := range map[string]struct {
		tool time.Duration
		want []time.Duration
	}{
		"fast tool":                     {time.Minute, nil},
		"ends just before the interval": {interval - time.Second, nil},
		"slow":                          {6 * time.Minute, []time.Duration{interval}},
		"hours":                         {5 * time.Hour, []time.Duration{interval, 2 * interval, 3 * interval}},
	} {
		t.Run(name, func(t *testing.T) {
			b := &batch{t: t}
			b.run(sleep(tc.tool))
			b.wantSent(tc.want...)
			if len(b.records.entries) != len(tc.want) || len(b.debug.results) != len(tc.want) {
				t.Errorf("recorded %v and logged %v for %d requests", b.records.entries, b.debug.results, len(tc.want))
			}
			for _, entry := range b.records.entries {
				if entry != (recorded{"chat", "selected", hit}) {
					t.Errorf("recorded %+v", entry)
				}
			}
		})
	}
}

// However long a tool runs, the number of requests is bounded.
func TestSettings(t *testing.T) {
	const day = 24 * time.Hour
	on, off := new(true), new(false)
	every := func(interval time.Duration, n int) (sent []time.Duration) {
		for i := range n {
			sent = append(sent, time.Duration(i+1)*interval)
		}
		return sent
	}
	for name, tc := range map[string]struct {
		settings Settings
		optIn    bool
		max      time.Duration
		want     []time.Duration
	}{
		"provider defaults":         {Settings{}, false, 0, every(interval, 3)},
		"one request":               {Settings{MaxRequests: 1}, false, 0, every(interval, 1)},
		"more than the default":     {Settings{MaxRequests: 24}, false, 0, every(interval, 24)},
		"interval":                  {Settings{Interval: time.Minute}, false, 285 * time.Second, every(time.Minute, 3)},
		"interval and requests":     {Settings{Interval: day, MaxRequests: 4}, false, 0, every(day, 4)},
		"longest useful interval":   {Settings{Interval: 285 * time.Second}, false, 285 * time.Second, every(285*time.Second, 3)},
		"interval outlasts cache":   {Settings{Enabled: on, Interval: 286 * time.Second}, false, 285 * time.Second, nil},
		"off":                       {Settings{Enabled: off, Interval: time.Minute, MaxRequests: 5}, false, 0, nil},
		"off by default":            {Settings{}, true, 0, nil},
		"tuning doesn't turn it on": {Settings{Interval: time.Minute, MaxRequests: 5}, true, 0, nil},
		"opted in":                  {Settings{Enabled: on}, true, 0, every(interval, 3)},
	} {
		t.Run(name, func(t *testing.T) {
			b := &batch{t: t, settings: tc.settings, optIn: tc.optIn, max: tc.max}
			b.run(sleep(100 * time.Hour))
			b.wantSent(tc.want...)
		})
	}
}

func TestRequestLimitPrecedence(t *testing.T) {
	for _, tc := range []struct{ user, provider, want int }{{0, 0, 3}, {0, 6, 6}, {3, 6, 3}, {1, 6, 1}, {9, 6, 9}} {
		b := &batch{t: t, settings: Settings{MaxRequests: tc.user}, requests: tc.provider}
		b.run(sleep(100 * time.Hour))
		if len(b.sent) != tc.want {
			t.Errorf("user limit %d, provider default %d: sent %d, want %d", tc.user, tc.provider, len(b.sent), tc.want)
		}
	}
}

// The next cache lifetime starts when a request is sent, not when it returns.
func TestIntervalRunsFromTheRequestStart(t *testing.T) {
	b := &batch{t: t, respond: func(context.Context, int) (core.Usage, error) {
		time.Sleep(20 * time.Second)
		return hit, nil
	}}
	b.run(sleep(2*interval + time.Minute))
	b.wantSent(interval, 2*interval)
}

func TestStopsAfterTheFirstMissOrFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		usage  core.Usage
		err    error
		result string
		billed int
	}{
		"miss":                {core.Usage{InputTokens: 9_000}, nil, "miss", 1},
		"rewritten":           {core.Usage{CachedInputTokens: 1_000, CacheWriteTokens: 8_000}, nil, "miss", 1},
		"failed":              {core.Usage{}, errors.New("status 429"), "failed", 0},
		"failed, but charged": {hit, errors.New("generated output"), "failed", 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := &batch{t: t, respond: func(context.Context, int) (core.Usage, error) { return tc.usage, tc.err }}
			b.run(sleep(time.Hour))
			b.wantSent(interval)
			if !slices.Equal(b.debug.results, []string{tc.result}) || len(b.records.entries) != tc.billed {
				t.Errorf("results = %v, billed = %v", b.debug.results, b.records.entries)
			}
		})
	}
}

func TestStopCancelsTheRequestInFlightAndKeepsItsUsage(t *testing.T) {
	b := &batch{t: t, respond: func(ctx context.Context, _ int) (core.Usage, error) {
		<-ctx.Done()
		return hit, ctx.Err()
	}}
	b.run(sleep(interval + time.Second))
	if !slices.Equal(b.debug.results, []string{"cancelled"}) || len(b.records.entries) != 1 {
		t.Errorf("results = %v, recorded = %v", b.debug.results, b.records.entries)
	}
}

func TestRequestsTimeOut(t *testing.T) {
	var took time.Duration
	b := &batch{t: t, respond: func(ctx context.Context, _ int) (core.Usage, error) {
		start := time.Now()
		<-ctx.Done()
		took = time.Since(start)
		return core.Usage{}, ctx.Err()
	}}
	b.run(sleep(time.Hour))
	b.wantSent(interval)
	if took != requestTimeout || !slices.Equal(b.debug.results, []string{"failed"}) {
		t.Errorf("request took %v, results %v", took, b.debug.results)
	}
}

// A long response can use up the interval before any tool starts. Warming then
// would also reach fast tools and questions.
func TestSkipsABatchThatStartsWhenWarmingIsDue(t *testing.T) {
	for elapsed, want := range map[time.Duration]int{
		interval - time.Second: 1,
		interval:               0,
		interval + time.Second: 0,
		interval + time.Hour:   0,
	} {
		synctest.Test(t, func(t *testing.T) {
			sent := 0
			turn := NewTurn(Settings{}, &core.Request{}, Host{})
			core.PromptWarmCapture(turn.Capture(t.Context()))(core.PromptWarm{Started: time.Now().Add(-elapsed), Interval: interval, DefaultOn: true, Send: func(context.Context) (core.Usage, error) {
				sent++
				return core.Usage{}, nil
			}})
			_, stop := turn.Start(t.Context(), "selected", true)
			time.Sleep(time.Hour)
			stop()
			if sent != want {
				t.Errorf("tools started %v after the request: sent %d, want %d", elapsed, sent, want)
			}
		})
	}
}

func TestReportsUsageOfTheModelTheTurnRanOn(t *testing.T) {
	for selected, want := range map[string]string{"selected": "selected", "": "wire"} {
		synctest.Test(t, func(t *testing.T) {
			var reported []recorded
			turn := NewTurn(Settings{}, &core.Request{Model: "before the switch"}, Host{Report: func(model string, usage core.Usage) {
				reported = append(reported, recorded{"", model, usage})
			}})
			core.PromptWarmCapture(turn.Capture(t.Context()))(core.PromptWarm{Model: "wire", Started: time.Now(), Interval: interval, DefaultOn: true, Send: func(context.Context) (core.Usage, error) {
				return hit, nil
			}})
			_, stop := turn.Start(t.Context(), selected, true)
			time.Sleep(interval + time.Minute)
			stop()
			if !slices.Equal(reported, []recorded{{"", want, hit}}) {
				t.Errorf("reported %+v, want one for %q", reported, want)
			}
		})
	}
}

func TestDoesNotWarmWhileAPersonIsAsked(t *testing.T) {
	approval := func(ctx context.Context) {
		_, _ = core.WithCodeModeApproval(ctx, func() (bool, error) {
			time.Sleep(time.Hour)
			return true, nil
		})
	}
	t.Run("approval", func(t *testing.T) {
		b := &batch{t: t}
		b.run(approval)
		b.wantSent()
	})
	t.Run("answered in time", func(t *testing.T) {
		b := &batch{t: t}
		b.run(func(ctx context.Context) {
			core.BeginHumanWait(ctx)()
			time.Sleep(6 * time.Minute)
		})
		b.wantSent(interval)
	})
	t.Run("asked during a request", func(t *testing.T) {
		var took time.Duration
		b := &batch{t: t, respond: func(ctx context.Context, _ int) (core.Usage, error) {
			start := time.Now()
			<-ctx.Done()
			took = time.Since(start)
			return core.Usage{}, ctx.Err()
		}}
		b.run(func(ctx context.Context) {
			time.Sleep(interval + time.Second)
			approval(ctx)
		})
		b.wantSent(interval)
		if took != time.Second || !slices.Equal(b.debug.results, []string{"cancelled"}) {
			t.Errorf("request took %v, results %v", took, b.debug.results)
		}
	})
	t.Run("by a sub-agent", func(t *testing.T) {
		b := &batch{t: t}
		b.run(func(ctx context.Context) {
			child := NewTurn(Settings{}, &core.Request{}, Host{})
			core.PromptWarmCapture(child.Capture(ctx))(core.PromptWarm{Started: time.Now(), Interval: interval, DefaultOn: true, Send: func(context.Context) (core.Usage, error) {
				t.Error("the sub-agent warmed its prompt")
				return hit, nil
			}})
			ctx, stop := child.Start(ctx, "child", true)
			defer stop()
			approval(ctx)
		})
		b.wantSent()
	})
}

func TestOnlyWarmsForAnotherTurn(t *testing.T) {
	b := &batch{t: t, final: true}
	b.run(sleep(time.Hour))
	b.wantSent()
}

func TestTurnIsOptional(t *testing.T) {
	for name, turn := range map[string]*Turn{
		"disabled":   NewTurn(Settings{Enabled: new(false)}, &core.Request{}, Host{}),
		"ephemeral":  NewTurn(Settings{}, &core.Request{Ephemeral: true}, Host{}),
		"persistent": NewTurn(Settings{}, &core.Request{Persistent: &core.PersistentTurn{}}, Host{}),
	} {
		if turn != nil {
			t.Errorf("%s request would be warmed", name)
		}
		if core.PromptWarmCapture(turn.Capture(t.Context())) != nil {
			t.Errorf("%s request was captured", name)
		}
		_, stop := turn.Start(t.Context(), "selected", true)
		stop()
	}
}
