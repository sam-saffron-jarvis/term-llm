package serve

import (
	"context"
	"io"
	"net/http"

	"github.com/term-llm/term-llm/internal/app/runtime/mcpstart"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
)

// Detached runs must retain device authority, including when a tool is
// activated later in the model loop. A resumed ID alone grants no installer rights.
func (rt *serveRuntime) skillRunContext(ctx context.Context, opts startResponseRunOptions) context.Context {
	peer := opts.skillPeer
	if opts.live != nil {
		peer = opts.live.linkedOwner.Principal()
	}
	if opts.resume != nil && opts.resume.LinkedDeviceID != "" {
		peer = linkeddevices.DevicePrincipal{DeviceID: opts.resume.LinkedDeviceID}
	} else if peer.DeviceID == "" {
		peer.DeviceID = opts.linkedDeviceID
	}
	if peer.DeviceID != "" {
		ctx = linkeddevices.WithDevicePrincipal((&http.Request{}).WithContext(ctx), peer).Context()
	}
	if len(opts.skillServers) > 0 {
		ctx = context.WithValue(ctx, skillServersKey{rt}, opts.skillServers)
	}
	return ctx
}

type skillServersKey struct{ runtime *serveRuntime }

// Only a host-resolved direct invocation supplies names. Never replay MCP
// startup from a transcript, client-supplied message or a skill listing.
func (rt *serveRuntime) connectDirectSkill(ctx context.Context, inputs []core.Message) {
	names, _ := ctx.Value(skillServersKey{rt}).([]string)
	if len(names) == 0 || len(inputs) == 0 {
		return
	}
	if rt.mcpManager == nil {
		_ = rt.ensureSkillMCPManagerLocked()
	}
	if note := rt.loadSkillMCP(ctx, names); note != "" {
		inputs[0].Parts = append(inputs[0].Parts, core.Part{Type: core.PartText, Text: note})
	}
}

func (rt *serveRuntime) ensureSkillMCPManagerLocked() error {
	if rt.mcpManager != nil || rt.engine == nil || rt.provider != nil && !rt.provider.Capabilities().ToolCalls {
		return nil
	}
	opts := mcpstart.MCPOptions{Provider: rt.provider, Model: rt.defaultModel, YoloMode: rt.yoloEnabled(), ToolDiscovery: rt.toolDiscovery}
	mgr, err := mcpstart.SkillManager(rt.mcpIdentity, mcpstart.ProxyLoader(rt.modelPolicyConfig, nil), opts, rt.engine)
	if err == nil {
		rt.setMCPManager(mgr)
	}
	return err
}

func (rt *serveRuntime) loadSkillMCP(ctx context.Context, names []string) string {
	mgr := rt.mcpManagerSnapshot()
	peer := linkedRuntimePrincipal(ctx)
	if peer.DeviceID == "" || mgr == nil {
		return mcp.LoadSkillMCP(ctx, mgr, names)
	}
	return mgr.LoadSharedSkillMCP(ctx, peer.MCPInstaller(), names)
}

// Keep ready runtime-only connections on an ordinary session refresh. The
// explicit picker still replaces the whole selection, including these servers.
func (rt *serveRuntime) effectiveMCPSelectionLocked(desired []string) []string {
	if rt.mcpManager == nil {
		return desired
	}
	manual := stringSet(mcpstart.ParseServerList(rt.mcpSetting))
	for _, name := range rt.mcpManager.EnabledServers() {
		if status, _ := rt.mcpManager.ServerStatus(name); !manual[name] && status == mcp.StatusReady {
			desired = append(desired, name)
		}
	}
	return normalizeMCPSelection(desired)
}

func (rt *serveRuntime) prepareSkillServers(ctx context.Context, selection *mcpstart.PreparedSelection, child *runpkg.SkillRunMetadata, warnings io.Writer, opts mcpstart.MCPOptions) error {
	if opts.Provider.Capabilities().ToolCalls {
		needsPlanner := rt.skillsSetup != nil || child != nil && len(child.MCP) > 0
		mgr, err := selection.EnableWithSkills(ctx, rt.engine, warnings, opts, needsPlanner)
		if err != nil {
			return err
		}
		rt.setMCPManager(mgr)
		rt.settings.MCP, rt.mcpSetting = selection.Durable, selection.Durable
	}
	runpkg.BindSkillMCP(ctx, rt.engine, rt.skillsSetup, rt.loadSkillMCP)
	if !rt.promptFrozen {
		rt.systemPrompt = rt.skillsSetup.RefreshPreloadedInstructions(rt.systemPrompt)
		if child != nil && len(child.MCP) > 0 {
			rt.systemPrompt += rt.loadSkillMCP(ctx, child.MCP)
		}
		rt.settings.SystemPrompt = rt.systemPrompt
	}
	return nil
}
