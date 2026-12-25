package serve

import (
	"context"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/tools"
)

// liveControlHost pins a router's authority to one call. Response-run snapshots,
// provider policy, and session mutations stay in root instead of leaking kernel
// internals into the routing package.
type liveControlHost struct {
	server *serveServer
	record *liveSession
}

var _ livecontrol.Host = liveControlHost{}
var _ livecontrol.ClassifyHost = liveControlHost{}

func (h liveControlHost) ControlProvider(ctx context.Context, id string) (core.Provider, error) {
	return h.server.newLiveControlProvider(ctx, id)
}
func (h liveControlHost) ControlAuthority(ctx context.Context, id string) context.Context {
	return h.server.withLiveControlAuthority(ctx, h.record, id)
}
func (h liveControlHost) ModelAuthority(ctx context.Context, id string) context.Context {
	return h.server.withLiveModelAuthority(ctx, h.record, id)
}
func (h liveControlHost) ControlBindingLabel(ctx context.Context, id string) string {
	return h.server.liveControlBindingLabel(ctx, id)
}
func (h liveControlHost) Touch()                        { h.record.touch() }
func (h liveControlHost) BoundSession() string          { return h.record.boundSession() }
func (h liveControlHost) LiveID() string                { return h.record.id }
func (h liveControlHost) LiveConfig() config.LiveConfig { return h.server.liveConfig() }
func (h liveControlHost) ClassifyState(ctx context.Context, id string, request live.RouteRequest) liveclassify.State {
	return h.server.liveClassifyState(ctx, id, request)
}
func (h liveControlHost) ClassifyStatus(ctx context.Context) (string, error) {
	return h.server.liveClassifyStatus(ctx)
}
func (h liveControlHost) NewSession(ctx context.Context, request tools.LiveNewSessionRequest) (tools.LiveNewSessionResult, error) {
	return h.server.startLiveNewSession(ctx, h.record, request)
}

func (h liveControlHost) Available() bool { return h.server != nil && h.record != nil }
