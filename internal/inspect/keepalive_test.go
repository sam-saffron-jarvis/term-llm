package inspect

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/cachewarm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

func rowText(rows []StatRow) string {
	var b strings.Builder
	for _, row := range rows {
		b.WriteString(row.Label + ": " + row.Value)
		if row.Time != nil {
			b.WriteString(" @" + row.Time.UTC().Format(time.TimeOnly))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func TestKeepaliveRows(t *testing.T) {
	at := time.Date(2026, 12, 23, 9, 30, 0, 0, time.UTC)
	live := cachewarm.Batch{Started: at, Model: "claude-opus-5-6", Interval: 270 * time.Second, Due: at.Add(270 * time.Second), MaxRequests: 6, MissUSD: .384}
	with := func(change func(*cachewarm.Batch)) *cachewarm.Batch {
		b := live
		change(&b)
		return &b
	}
	done := with(func(b *cachewarm.Batch) {
		b.Started, b.Ended = at.Add(-time.Hour), at.Add(-30*time.Minute)
		b.Requests, b.SpentUSD, b.Stopped = 3, .288, cachewarm.StopBudget
	})
	const costs = "Costs: Estimates from standard API list prices, not your bill or plan usage\n"
	for name, tc := range map[string]struct {
		stats cachewarm.Stats
		want  string
	}{
		"nothing yet": {cachewarm.Stats{}, "Now: No active timer here\nEarlier: No keepalives recorded. They need prompt_cache_keepalive and tools that outlast the interval\n"},
		"before the first request": {cachewarm.Stats{Current: &live}, `Now: Waiting for tools
Next request:  @09:34:30
Interval: 4m30s after the last request
Model: claude-opus-5-6
Requests: 0 of at most 6
Spent: about $0
Extra cost of a miss: about $0.384. Requests stop before their estimated total reaches it
` + costs},
		"running, with an earlier wait": {cachewarm.Stats{Requests: 5, SpentUSD: .48, Last: done, Current: with(func(b *cachewarm.Batch) {
			b.Requests, b.SpentUSD, b.Due, b.Interval = 1, .096, time.Time{}, 27*time.Minute
		})}, `Now: Sending a request
Interval: 27m after the last request
Model: claude-opus-5-6
Requests: 1 of at most 6
Spent: about $0.096
Extra cost of a miss: about $0.384. Requests stop before their estimated total reaches it
Last wait: 3 of at most 6 requests with claude-opus-5-6, every 4m30s. Another would reach or exceed the estimated extra cost of a miss. @09:00:00
Last wait spent: about $0.288
Extra cost of a miss then: about $0.384. Requests stop before their estimated total reaches it
This conversation: 5 requests, about $0.480
` + costs},
		"no price": {cachewarm.Stats{Requests: 2, Unpriced: 2, Last: with(func(b *cachewarm.Batch) {
			b.Requests, b.Unpriced, b.MissUSD, b.Model = 2, 2, 0, "wire"
		})}, `Now: No active timer here
Last wait: 2 of at most 6 requests with wire, every 4m30s. Still running elsewhere, or interrupted. @09:30:00
Last wait spent: unknown cost
Extra cost of a miss then: Unknown, no local price for this model. Only the request limit applies
This conversation: 2 requests, unknown cost
` + costs},
	} {
		if got := rowText(keepaliveRows(tc.stats, true)); got != tc.want {
			t.Errorf("%s:\n%s\nwant:\n%s", name, got, tc.want)
		}
	}
	// The saved state of the running batch isn't an earlier wait.
	if got := rowText(keepaliveRows(cachewarm.Stats{Requests: 1, Last: &live, Current: &live}, true)); strings.Contains(got, "Last wait") {
		t.Errorf("the running batch shows twice:\n%s", got)
	}
	for _, stop := range []cachewarm.Stop{cachewarm.StopTools, cachewarm.StopLimit, cachewarm.StopBudget, cachewarm.StopMiss, cachewarm.StopFailed, cachewarm.StopQuestion, cachewarm.StopLate} {
		if stopReason(stop) == stopReason("") {
			t.Errorf("%s has no description", stop)
		}
	}
	if got := keepaliveState(*with(func(b *cachewarm.Batch) { b.Asking = true })); !strings.Contains(got, "Paused") {
		t.Errorf("while asking: %s", got)
	}
	if got := spent(.01, 3, 1); got != "about $0.010, plus 1 request of unknown cost" {
		t.Error(got)
	}
}

func TestDollars(t *testing.T) {
	for usd, want := range map[float64]string{0: "$0", .000035: "$0.000035", .0013: "$0.0013", .096: "$0.096", .384: "$0.384", 1.5: "$1.50", 12.345: "$12.35"} {
		if got := dollars(usd); got != want {
			t.Errorf("dollars(%v) = %s, want %s", usd, got, want)
		}
	}
}

type keepaliveProvider struct{ *mockprovider.MockProvider }

func (p keepaliveProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if capture := core.PromptWarmCapture(ctx); capture != nil {
		used := core.Usage{CachedInputTokens: 80_000, InputTokens: 20_000}
		capture(core.PromptWarm{Model: "claude-opus-5-6", Started: time.Now(), Interval: time.Minute, DefaultOn: true, Expect: used, Send: func(context.Context) (core.Usage, error) {
			return used, nil
		}})
	}
	return p.MockProvider.Stream(ctx, req)
}

type slowTool struct{ run func() }

func (slowTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: "slow", Schema: map[string]any{"type": "object"}}
}
func (slowTool) Preview(json.RawMessage) string { return "" }
func (s slowTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	s.run()
	return core.TextOutput("done"), nil
}

// The statistics follow a run and outlive its engine.
func TestCacheKeepaliveOfARun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		if err := store.Create(t.Context(), &session.Session{ID: "chat", Provider: "mock", Model: "mock"}); err != nil {
			t.Fatal(err)
		}
		provider := keepaliveProvider{mockprovider.NewMockProvider("mock")}
		provider.AddToolCall("1", "slow", map[string]any{}).AddTextResponse("finished")
		eng := engine.NewEngine(provider, nil)
		check := func(when, sessionID string, eng *engine.Engine, want ...string) {
			t.Helper()
			got := rowText(CacheKeepalive(store, eng, sessionID))
			for _, want := range want {
				if !strings.Contains(got, want) {
					t.Errorf("%s: no %q in\n%s", when, want, got)
				}
			}
		}
		tool := slowTool{func() {
			check("at once", "chat", eng, "Waiting for tools", "0 of at most 3")
			check("another session", "other", eng, "No keepalives recorded")
			time.Sleep(90 * time.Second)
			check("after a request", "chat", eng, "Waiting for tools", "Requests: 1 of", "Spent: about $0.096", "This conversation: 1 request, about $0.096")
			time.Sleep(time.Hour)
			check("at the end", "chat", eng, "No more requests", "3 of at most 3", "about $0.288")
		}}
		eng.RegisterTool(tool)
		eng.SetSessionRecords(session.EngineRecords(store))
		eng.SetCacheKeepalive(func(string) cachewarm.Settings { return cachewarm.Settings{} })
		check("before", "chat", eng, "No keepalives recorded")
		stream, err := eng.Stream(t.Context(), core.Request{SessionID: "chat", MaxTurns: 5, Tools: []core.ToolSpec{tool.Spec()}, Messages: []core.Message{core.UserText("go")}})
		if err != nil {
			t.Fatal(err)
		}
		defer stream.Close()
		for err == nil {
			_, err = stream.Recv()
		}
		check("afterwards", "chat", eng, "No active timer here", "Last wait: 3 of at most 3")
		check("without a runtime", "chat", nil, "No active timer here", "Last wait: 3 of at most 3", "3 requests, about $0.288")
	})
}

// What can't be read must not look like nothing happened.
func TestCacheKeepaliveUnreadable(t *testing.T) {
	store, err := session.NewStore(session.Config{Enabled: true, Path: filepath.Join(t.TempDir(), "sessions.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.Create(t.Context(), &session.Session{ID: "chat", Provider: "mock", Model: "mock"}); err != nil {
		t.Fatal(err)
	}
	if err := session.EngineRecords(store).SaveSessionRecord(t.Context(), "chat", "prompt_cache_keepalive", []byte("{")); err != nil {
		t.Fatal(err)
	}
	for name, store := range map[string]session.Store{"not stored": nil, "corrupt": store} {
		if got := rowText(CacheKeepalive(store, nil, "chat")); got != "Now: No active timer here\nEarlier: Saved keepalives are unavailable\n" {
			t.Errorf("%s:\n%s", name, got)
		}
	}
}
