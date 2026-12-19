package agentbarrier

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type stopKey struct{}

func ContextWithStop(ctx context.Context, stopped *atomic.Bool) context.Context {
	return context.WithValue(ctx, stopKey{}, stopped)
}

func StopRequested(ctx context.Context) (bool, bool) {
	stopped, ok := ctx.Value(stopKey{}).(*atomic.Bool)
	return ok && stopped.Load(), ok
}

// RunContext preserves human authority and lifecycle routing across view changes.
func RunContext(ctx context.Context, sessionID string, stopped *atomic.Bool, barrier bool, wake func(string)) context.Context {
	ctx = ContextWithStop(core.ContextWithSessionID(ctx, sessionID), stopped)
	ctx = tools.ContextWithQueueAgentOrigin(ctx, tools.QueueAgentOriginContext{Origin: tools.QueueAgentOriginTUI, SessionID: sessionID, ResponseID: parentResponseID(ctx)})
	ctx = tools.ContextWithAgentCompletionWake(ctx, wake)
	if wake != nil {
		ctx = tools.ContextWithAgentAwaitHost(ctx)
	}
	if barrier {
		ctx, _ = tools.WithAgentCollectionScope(ctx)
		ctx = tools.ContextWithAgentRecoveryNotice(ctx)
	}
	return ctx
}

// Pending excludes deleted/archived parents before reconciling child state.
func Pending(ctx context.Context, store session.Store, parentID string) ([]session.AgentRun, error) {
	events, _, err := PendingWake(ctx, store, parentID)
	return events, err
}

// PendingWakeState coalesces the barrier, eager notify_when_done events and
// durable await_agents watches for one TUI lifecycle admission.
func PendingWakeState(ctx context.Context, store session.Store, parentID string) (tools.PendingAgentWakeResult, error) {
	var result tools.PendingAgentWakeResult
	parent, err := store.Get(ctx, parentID)
	if errors.Is(err, session.ErrNotFound) || errors.Is(err, sql.ErrNoRows) {
		return result, nil
	}
	if err != nil || parent == nil || parent.Archived {
		return result, err
	}
	delivery := session.AsAgentRunDeliveryStore(store)
	return tools.PendingAgentWake(ctx, delivery, parentID)
}

// PendingWake preserves the barrier/eager summary for existing callers.
func PendingWake(ctx context.Context, store session.Store, parentID string) ([]session.AgentRun, bool, error) {
	result, err := PendingWakeState(ctx, store, parentID)
	if err != nil {
		return nil, false, err
	}
	return result.Events, result.Barrier, nil
}

// ProviderSettings restores durable selection, falling back for older sessions.
func ProviderSettings(sess *session.Session, provider, model string) (string, string) {
	if key := strings.TrimSpace(sess.ProviderKey); key != "" {
		provider = key
	}
	if name := strings.TrimSpace(sess.Model); name != "" {
		model = name
	}
	return provider, model
}

// ExecutionContext observes Stop under the caller's run-publication lock. A
// human cancellation before registration must not be lost by detached ownership.
func ExecutionContext(owner context.Context, stopped *atomic.Bool) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(owner)
	if stopped.Load() {
		cancel()
	}
	return ContextWithStop(ctx, stopped), cancel
}

// CheckRun observes human Stop even while cancellation is waiting on publication.
func CheckRun(ctx context.Context) error {
	if stopped, _ := StopRequested(ctx); stopped {
		return context.Canceled
	}
	return ctx.Err()
}
