package serve

import (
	"context"
	"slices"
)

// Only the owner's interactive Web path admits this grant. uiSession alone
// also includes notifications, linked devices, live delegates and wake-ups.
func (s *serveServer) personalHistoryAgents(ctx context.Context, interactive bool) []string {
	if !interactive || !s.cfg.ui || s.cfgRef == nil || linkedRuntimePrincipal(ctx).DeviceID != "" {
		return nil
	}
	return slices.Clone(s.cfgRef.Web.SessionHistoryAgents)
}

// Rebind to the runtime actually executing the turn (also after agent/model
// switches). mcpIdentity is the trusted registry identity, never a YAML name.
func (rt *serveRuntime) personalHistoryAgent(ctx context.Context, sessionID string, shared bool) string {
	run := responseRunFromContext(ctx)
	if rt.platform != "web" || shared || run == nil || run.sessionID != sessionID || run.linkedDeviceID != "" || run.activeParent != nil {
		return ""
	}
	if rt.mcpIdentity != rt.agentName || !slices.Contains(run.personalHistoryAgents, rt.mcpIdentity) {
		return ""
	}
	return rt.mcpIdentity
}
