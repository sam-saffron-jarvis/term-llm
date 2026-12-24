package engine

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// UsageCheckpointCallback receives usage a provider reported for model calls
// whose output is already committed, while the provider turn is still running.
//
// Only providers that run their own tool loop produce checkpoints: one of their
// turns spans many model calls and their tools, so its usage would otherwise be
// invisible until the whole loop ends. The engine checkpoints as each tool call
// is dispatched. A nil return means the host recorded the usage, and the engine
// leaves it out of the metrics it reports when the turn completes. On an error
// the usage stays in those metrics.
type UsageCheckpointCallback func(ctx context.Context, turnIndex int, usage core.Usage) error

// SetUsageCheckpointCallback sets the callback for usage committed during a
// provider-run tool loop. The turn's count, tool calls and remaining usage still
// arrive through TurnCompletedCallback.
// Thread-safe: can be called while streaming is in progress.
func (e *Engine) SetUsageCheckpointCallback(cb UsageCheckpointCallback) {
	e.callbackMu.Lock()
	e.onUsageCheckpoint = cb
	e.callbackMu.Unlock()
}

// usageCheckpointCallback returns the callback only for a provider whose turn
// can span several model calls; every other turn completes after one call.
func (e *Engine) usageCheckpointCallback() UsageCheckpointCallback {
	e.callbackMu.RLock()
	cb := e.onUsageCheckpoint
	e.callbackMu.RUnlock()
	if cb == nil || !e.provider.Capabilities().InlineToolLoop {
		return nil
	}
	return cb
}

// usageReported checkpoints late reports once an inline tool has committed
// the attempt. Otherwise the first inline tool dispatch carries the usage.
func (t *providerTurnFrame) usageReported(ctx context.Context, attempt int, cb UsageCheckpointCallback, usage core.Usage) {
	t.pendingUsage.Add(usage)
	if t.syncToolsExecuted {
		t.checkpointUsage(ctx, attempt, cb)
	}
}

func (t *providerTurnFrame) checkpointUsage(ctx context.Context, attempt int, cb UsageCheckpointCallback) {
	if cb == nil || !t.scratchpadCommitted || t.pendingUsage.BillableCountersZero() {
		return
	}
	cbCtx, cancel := callbackContext(ctx)
	defer cancel()
	if cb(cbCtx, attempt, t.pendingUsage) != nil {
		return
	}
	t.checkpointedUsage.Add(t.pendingUsage)
	t.pendingUsage = core.Usage{}
}

// The terminal event still contains every counter; exclude only amounts the
// host has already stored. The stream forwards the untouched terminal event
// so consumers that count it as a turn continue to see exactly one.
func (t *providerTurnFrame) addUncheckpointedUsage(usage core.Usage) {
	recorded := &t.checkpointedUsage
	t.turnMetrics.AddUsage(core.Usage{
		InputTokens:        consumeCheckpoint(usage.InputTokens, &recorded.InputTokens),
		OutputTokens:       consumeCheckpoint(usage.OutputTokens, &recorded.OutputTokens),
		CachedInputTokens:  consumeCheckpoint(usage.CachedInputTokens, &recorded.CachedInputTokens),
		CacheWriteTokens:   consumeCheckpoint(usage.CacheWriteTokens, &recorded.CacheWriteTokens),
		CacheWrite1hTokens: consumeCheckpoint(usage.CacheWrite1hTokens, &recorded.CacheWrite1hTokens),
		WebSearchRequests:  consumeCheckpoint(usage.WebSearchRequests, &recorded.WebSearchRequests),
		Billing:            usage.Billing,
	})
}

func consumeCheckpoint(total int, recorded *int) int {
	covered := min(max(0, total), *recorded)
	*recorded -= covered
	return total - covered
}
