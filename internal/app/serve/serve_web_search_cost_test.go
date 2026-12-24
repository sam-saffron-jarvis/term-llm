package serve

import (
	"context"
	"math"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/sessioncost"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestChildCostsIncludeWebSearches(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	srv, store, _ := newAgentWakeFixture(t, mockprovider.NewMockProvider("mock"))
	ctx := context.Background()
	child := &session.Session{ID: "child", ParentID: "wake-parent", Provider: "debug", Model: "claude-opus-5", IsSubagent: true}
	if err := store.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	usage := core.Usage{InputTokens: 1_000_000, WebSearchRequests: 3}
	if err := store.UpdateMetrics(ctx, child.ID, 1, 0, usage.InputTokens, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := store.RecordModelUsage(ctx, child.ID, session.NewModelUsage(child.Model, session.ModelUsageMain, usage, 1, 0)); err != nil {
		t.Fatal(err)
	}

	const want = 5.03 // $5 of input and three 1-cent searches
	if got, _, err := sessioncost.Load(ctx, store, "wake-parent", false); err != nil || math.Abs(got.Descendants.APIValue.Known()-want) > 1e-9 || got.Descendants.APIValue.Partial {
		t.Fatalf("delegated cost = %+v, %v, want %g", got, err, want)
	}
	projection, err := srv.projectSessionChildren(ctx, "wake-parent")
	if err != nil || len(projection.Items) != 1 || projection.Items[0].CostUSD == nil {
		t.Fatalf("children = %+v, %v", projection, err)
	}
	if got := *projection.Items[0].CostUSD; math.Abs(got-want) > 1e-9 {
		t.Fatalf("child cost = %g, want %g", got, want)
	}
}

func TestSubagentUsageEventCarriesWebSearches(t *testing.T) {
	event := subagentEventFromLLM(core.Event{Type: core.EventUsage, Use: &core.Usage{InputTokens: 1, WebSearchRequests: 2}})
	if event.Type != tools.SubagentEventUsage || event.WebSearchRequests != 2 {
		t.Fatalf("event = %+v", event)
	}
	rt := &serveRuntime{}
	event.Model = "claude-opus-5"
	rt.recordSubagentStats("child", event)
	if calls, _ := rt.stats.stats.UsageCalls(); len(calls) != 1 || calls[0].WebSearchRequests != 2 {
		t.Fatalf("calls = %+v", calls)
	}
}
