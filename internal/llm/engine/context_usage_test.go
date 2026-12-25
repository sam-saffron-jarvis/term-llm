package engine

import (
	"context"
	"io"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// A provider that manages its own context reports occupancy for display. The
// engine must surface and forward it without enabling any context management.
func TestReportedContextIsDisplayOnly(t *testing.T) {
	t.Parallel()
	for _, withTools := range []bool{false, true} {
		t.Run(map[bool]string{false: "simple", true: "agentic"}[withTools], func(t *testing.T) {
			t.Parallel()
			testReportedContextIsDisplayOnly(t, withTools)
		})
	}
}

func testReportedContextIsDisplayOnly(t *testing.T, withTools bool) {
	provider := &fakeProvider{
		capabilities:    core.Capabilities{ManagesOwnContext: true, ToolCalls: withTools},
		hasCapabilities: true,
		script: func(call int, req core.Request) []core.Event {
			return []core.Event{
				{Type: core.EventContextUsage, Context: &core.ContextUsage{UsedTokens: 25514}},
				{Type: core.EventTextDelta, Text: "hi"},
				{Type: core.EventContextUsage, Context: &core.ContextUsage{UsedTokens: 25670, Window: 1_000_000}},
				{Type: core.EventUsage, Use: &core.Usage{InputTokens: 6, CachedInputTokens: 63699, CacheWriteTokens: 13071, OutputTokens: 184}},
				{Type: core.EventDone},
			}
		},
	}
	e := NewEngine(provider, nil)
	e.ConfigureContextManagement(provider, "claude-bin", "opus", true)

	req := core.Request{Model: "opus", Messages: []core.Message{core.UserText("hi")}}
	if withTools {
		tool := &countingSearchTool{}
		e.RegisterTool(tool)
		req.Tools = []core.ToolSpec{tool.Spec()}
	}
	stream, err := e.Stream(context.Background(), req)
	must.NoErr(t, err, "Stream() error")
	forwarded := 0
	for {
		ev, err := stream.Recv()
		if err == io.EOF {
			break
		}
		must.NoErr(t, err, "Recv() error")
		if ev.Type == core.EventContextUsage {
			forwarded++
		}
	}
	if forwarded != 2 {
		t.Fatalf("forwarded %d context events, want 2", forwarded)
	}
	if got, want := e.ContextUsage(), (core.ContextUsage{UsedTokens: 25670, Window: 1_000_000}); got != want {
		t.Fatalf("ContextUsage() = %+v, want %+v", got, want)
	}
	if got := e.InputLimit(); got != 0 {
		t.Fatalf("InputLimit() = %d, want 0 for a self-managed provider", got)
	}
	if _, _, enabled := e.CompactionThresholds(); enabled {
		t.Fatal("compaction enabled for a self-managed provider")
	}
	if total, _, window := e.ContextEstimateSnapshotFor("claude-bin", "opus"); total != 25670 || window != 1_000_000 {
		t.Fatalf("persisted context for the active model = %d/%d", total, window)
	}
	if total, _, window := e.ContextEstimateSnapshotFor("claude-bin", "sonnet"); total != 25670 || window != 0 {
		t.Fatalf("persisted context under a different model = %d/%d; want tokens only", total, window)
	}
	// The summed per-turn billing usage must not become a context baseline.
	if got := e.LastTotalTokens(); got != 0 {
		t.Fatalf("LastTotalTokens() = %d, want 0", got)
	}

	// Re-configuring the same provider/model (every serve request does) keeps
	// the reading; switching models drops it.
	e.ConfigureContextManagement(provider, "claude-bin", "opus", true)
	if got := e.ContextUsage().UsedTokens; got != 25670 {
		t.Fatalf("ContextUsage().UsedTokens after same-model configure = %d, want 25670", got)
	}
	e.ConfigureContextManagement(provider, "claude-bin", "sonnet", true)
	if got := e.ContextUsage(); got != (core.ContextUsage{}) {
		t.Fatalf("ContextUsage() after model switch = %+v, want empty", got)
	}
}

func TestTrackedContextWindowRestoresAsDisplayFallback(t *testing.T) {
	const providerName, modelName = "chatgpt", "test-model"
	provider := &fakeProvider{}
	e := NewEngine(provider, nil)
	e.ConfigureContextManagement(provider, providerName, modelName, true)
	e.SetContextEstimateBaseline(7_700, 4)
	e.RestoreContextWindow(providerName, modelName, 272_000)
	if got := e.ContextUsage(); got != (core.ContextUsage{UsedTokens: 7_700, Window: 272_000}) {
		t.Fatalf("restored context = %+v", got)
	}
	if got := e.InputLimit(); got != 0 {
		t.Fatalf("restored display window set engine input limit to %d", got)
	}

	// A newer effective input limit and usage supersede the saved reading.
	e.SetContextTracking(200_000)
	e.recordUsageBaseline(e.InputLimit(), &core.Usage{InputTokens: 8_000, OutputTokens: 100}, 5, true)
	if total, count, window := e.ContextEstimateSnapshotFor(providerName, modelName); total != 8_100 || count != 6 || window != 200_000 {
		t.Fatalf("live snapshot = %d/%d (%d messages)", total, window, count)
	}
	// Totals summed over a provider's own model calls don't inflate the context.
	e.recordUsageBaseline(e.InputLimit(), &core.Usage{InputTokens: 6, CachedInputTokens: 150_000, CacheWriteTokens: 90_000, OutputTokens: 700, ContextTokens: 9_000}, 5, true)
	if got := e.LastTotalTokens(); got != 9_000 {
		t.Fatalf("context after a native search = %d", got)
	}
	if _, _, window := e.ContextEstimateSnapshotFor(providerName, "other-model"); window != 0 {
		t.Fatalf("saved a window for a different model: %d", window)
	}
	e.ConfigureContextManagement(provider, providerName, "other-model", true)
	if got := e.ContextUsage().Window; got != 0 {
		t.Fatalf("new model inherited the saved window: %d", got)
	}
}

// The provider owns window retention. A reading with an unknown window (a
// mid-run model change) must not inherit the previous model's window.
func TestReportedContextDoesNotInheritWindow(t *testing.T) {
	t.Parallel()
	e := NewEngine(&fakeProvider{}, nil)
	e.observeReportedContext(core.Event{Type: core.EventContextUsage, Context: &core.ContextUsage{UsedTokens: 25670, Window: 1_000_000}})
	e.observeReportedContext(core.Event{Type: core.EventContextUsage, Context: &core.ContextUsage{UsedTokens: 26003}})
	if got, want := e.ContextUsage(), (core.ContextUsage{UsedTokens: 26003}); got != want {
		t.Fatalf("ContextUsage() = %+v, want %+v", got, want)
	}
}
