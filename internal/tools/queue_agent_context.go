package tools

import (
	"context"

	"github.com/term-llm/term-llm/internal/tools/agentctx"
)

type subagentEventCallbackContextKey struct{}

// ContextWithSubagentEventCallback installs a request-scoped, trusted progress
// sink. It is used by spawn_agent and wait_for_jobs; arguments cannot replace it.
// A nil callback masks an inherited sink at a child execution boundary.
func ContextWithSubagentEventCallback(ctx context.Context, callback SubagentEventCallback) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, subagentEventCallbackContextKey{}, callback)
}

// SubagentEventCallbackFromContext returns the runtime-owned progress sink.
func SubagentEventCallbackFromContext(ctx context.Context) SubagentEventCallback {
	if ctx == nil {
		return nil
	}
	callback, _ := ctx.Value(subagentEventCallbackContextKey{}).(SubagentEventCallback)
	return callback
}

const (
	QueueAgentOriginWeb                  = agentctx.QueueAgentOriginWeb
	QueueAgentOriginTUI                  = agentctx.QueueAgentOriginTUI
	QueueAgentOriginTelegram             = agentctx.QueueAgentOriginTelegram
	QueueAgentNotifyOriginHeader         = agentctx.QueueAgentNotifyOriginHeader
	QueueAgentNotifySessionIDHeader      = agentctx.QueueAgentNotifySessionIDHeader
	QueueAgentNotifyTelegramChatIDHeader = agentctx.QueueAgentNotifyTelegramChatIDHeader
)

type QueueAgentOriginContext = agentctx.QueueAgentOriginContext

func ContextWithAgentCompletionWake(ctx context.Context, wake func(string)) context.Context {
	return agentctx.ContextWithAgentCompletionWake(ctx, wake)
}

var agentCompletionWake = agentctx.CompletionWake

func ContextWithQueueAgentOrigin(ctx context.Context, origin QueueAgentOriginContext) context.Context {
	return agentctx.ContextWithQueueAgentOrigin(ctx, origin)
}

var QueueAgentOriginFromContext = agentctx.QueueAgentOriginFromContext

func ContextWithAgentRecoveryNotice(ctx context.Context) context.Context {
	return agentctx.ContextWithAgentRecoveryNotice(ctx)
}

var agentRecoveryNotice = agentctx.RecoveryNotice

func ContextWithAgentLifecycleWake(ctx context.Context, wake func(string)) context.Context {
	return agentctx.ContextWithAgentLifecycleWake(ctx, wake)
}
func ContextWithAgentLifecycleRestricted(ctx context.Context) context.Context {
	return agentctx.ContextWithAgentLifecycleRestricted(ctx)
}

var agentLifecycleRestricted = agentctx.LifecycleRestricted
