package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/gemini"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
)

type webCapabilityTestTool struct{ name string }

func (t webCapabilityTestTool) Spec() core.ToolSpec { return core.ToolSpec{Name: t.name} }
func (t webCapabilityTestTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput(""), nil
}
func (t webCapabilityTestTool) Preview(json.RawMessage) string { return "" }

func TestRuntimeApprovalPolicyReportsApprovalActions(t *testing.T) {
	if policy := runtimeApprovalPolicy(nil); policy["approval_actions"] != nil {
		t.Fatalf("unknown runtime must not claim an approval capability: %#v", policy)
	}
	runtime := &serveRuntime{approvalDefault: tools.ModePrompt}
	if policy := runtimeApprovalPolicy(runtime); policy["approval_actions"] != nil {
		t.Fatalf("uninspected runtime must stay unknown: %#v", policy)
	}

	registered := engine.NewEngine(nil, engine.NewToolRegistry())
	registered.Tools().Register(webCapabilityTestTool{name: tools.ActivateSkillToolName})
	registered.Tools().Register(webCapabilityTestTool{name: core.WebSearchToolName})
	registered.Tools().Register(webCapabilityTestTool{name: core.ReadURLToolName})
	policy := runtimeApprovalPolicy(&serveRuntime{approvalDefault: tools.ModePrompt, engine: registered})
	if policy["approval_actions"] != false || policy["controls_available"] != false {
		t.Fatalf("skill-only runtime policy = %#v, want no approval-governed actions", policy)
	}

	governed := engine.NewEngine(nil, engine.NewToolRegistry())
	governed.Tools().Register(webCapabilityTestTool{name: tools.ShellToolName})
	policy = runtimeApprovalPolicy(&serveRuntime{approvalDefault: tools.ModePrompt, engine: governed})
	if policy["approval_actions"] != true {
		t.Fatalf("shell runtime policy = %#v, want approval-governed actions", policy)
	}
	governed.SetAllowedToolsFilter([]string{})
	policy = runtimeApprovalPolicy(&serveRuntime{approvalDefault: tools.ModePrompt, engine: governed})
	if policy["approval_actions"] != false {
		t.Fatalf("filtered shell runtime policy = %#v, want no executable approval-governed actions", policy)
	}

	governed = engine.NewEngine(nil, engine.NewToolRegistry())
	governed.Tools().Register(webCapabilityTestTool{name: tools.ShellToolName})
	policy = runtimeApprovalPolicy(&serveRuntime{approvalDefault: tools.ModeAuto, engine: governed, provider: gemini.NewWithOptions("test", "lyria-3.5", gemini.Options{})})
	if policy["approval_actions"] != false || policy["controls_available"] != false {
		t.Fatalf("model without tool calls exposed registered tools in approval policy: %#v", policy)
	}

	mcpOnly := engine.NewEngine(nil, engine.NewToolRegistry())
	mcpOnly.Tools().RegisterDeferred(mcp.NewCatalogMCPTool(nil, mcp.CatalogTool{Name: "unnamespaced_remote_tool"}))
	mcpOnly.Tools().Register(tools.NewSetOutputTool("set_test_output", "value", "Set output", nil))
	policy = runtimeApprovalPolicy(&serveRuntime{approvalDefault: tools.ModePrompt, engine: mcpOnly})
	if policy["approval_actions"] != false {
		t.Fatalf("MCP and output runtime policy = %#v, want no local approvals", policy)
	}
}

func TestServeApprovalSetupRequiresUsableTools(t *testing.T) {
	cfg := &config.Config{Guardian: config.GuardianConfig{Backend: "invalid-test-backend"}}
	chat := mockprovider.NewMockProvider("chat")
	music := gemini.NewWithOptions("test", "lyria-3.5", gemini.Options{})
	skillsSetup, _ := serveSkillTestSetup(t)
	for _, tc := range []struct {
		name      string
		provider  core.Provider
		settings  SessionSettings
		skills    *skills.Setup
		wantError bool
	}{
		{name: "no local tools", provider: chat},
		{name: "approval-free tools", provider: chat, settings: SessionSettings{Tools: tools.AskUserToolName}},
		{name: "instruction-only skills", provider: chat, settings: SessionSettings{Tools: tools.AskUserToolName}, skills: skillsSetup},
		{name: "MCP selection with approval-free local tools", provider: chat, settings: SessionSettings{Tools: tools.AskUserToolName, MCP: "example"}},
		{name: "filtered tools", provider: chat, settings: SessionSettings{Tools: tools.ShellToolName, ExcludeTools: []string{tools.ShellToolName}}},
		{name: "model cannot use configured tools", provider: music, settings: SessionSettings{Tools: tools.ShellToolName}},
		{name: "approval-managed shell fails closed", provider: chat, settings: SessionSettings{Tools: tools.ShellToolName}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng, mgr, err := newServeEngineWithToolsMode(cfg, tc.settings, tc.provider, "test", "", approval.ResolvedMode{Mode: tools.ModeAuto}, approval.RuntimeOptions{Headless: true}, nil, tc.skills)
			if tc.wantError {
				if err == nil || !strings.Contains(err.Error(), "auto approval unavailable") {
					t.Fatalf("setup error = %v, want Guardian configuration error", err)
				}
				return
			}
			must.NoErr(t, err)
			if mgr != nil {
				t.Cleanup(mgr.ApprovalMgr.Close)
				if mgr.ApprovalMgr.ApprovalMode() == tools.ModeAuto || mgr.ApprovalMgr.GuardianReviewerAvailable() {
					t.Fatal("approval-free setup activated Auto or installed a reviewer")
				}
				if !tc.provider.Capabilities().ToolCalls {
					t.Fatal("tool-incapable provider got a local tool manager")
				}
			}
			rt := &serveRuntime{engine: eng, toolMgr: mgr, provider: tc.provider, approvalDefault: tools.ModeAuto}
			if policy := runtimeApprovalPolicy(rt); policy["approval_actions"] != false || policy["controls_available"] != false {
				t.Fatalf("runtime policy = %#v, want no approval controls", policy)
			}
		})
	}
}

func TestLiveMCPDoesNotActivateGuardianForApprovalFreeSession(t *testing.T) {
	writeServeMCPConfig(t, map[string]mcp.ServerConfig{"greeter": newServeMCPHTTPTestServer(t)})
	cfg := runtimeInputsTestConfig()
	cfg.Guardian.Backend = "invalid-test-backend"
	prepare := func(names string, mode tools.ApprovalMode) (*cmdRunEnvironment, error) {
		runner := &cmdRunner{baseCfg: cfg, defaults: cmdRunnerOptions{
			Tools: names, ToolsSet: true, ApprovalMode: mode, ApprovalModeSet: true, ApprovalHeadless: true,
		}}
		return runner.prepare(context.Background(), run.Request{
			SessionID: "chat", Platform: run.PlatformWeb, ProviderInstance: mockprovider.NewMockProvider("mock"),
		}, nil)
	}
	env, err := prepare(tools.AskUserToolName, tools.ModeAuto)
	must.NoErr(t, err)
	defer env.Close()
	rt := env.runtime
	manager := newServeSessionManager(time.Minute, 10, nil)
	defer manager.Close()
	putTestSession(manager, "chat", rt)
	server := &serveServer{sessionMgr: manager}
	rr := webtest.Serve(server.handleSessionByID, webtest.JSON(http.MethodPatch, "/v1/sessions/chat/mcp", `{"enabled":["greeter"]}`))
	webtest.Status(t, rr, http.StatusOK, "MCP enable")
	tool, ok := rt.engine.Tools().Get("greeter__greet")
	if !ok {
		t.Fatal("MCP tool was not registered")
	}
	output, err := tool.Execute(context.Background(), json.RawMessage(`{"name":"test"}`))
	if err != nil || output.IsError || !strings.Contains(output.Content, "hi test") {
		t.Fatalf("MCP tool did not execute without Guardian: %#v, %v", output, err)
	}
	policy := runtimeApprovalPolicy(rt)
	if policy["controls_available"] != false || policy["approval_actions"] != false || policy["guardian_available"] != false ||
		policy["requested_mode"] != "auto" || policy["effective_mode"] != "prompt" {
		t.Fatalf("MCP selection changed approval policy: %#v", policy)
	}
	rr = webtest.Serve(server.handleSessionByID, webtest.JSON(http.MethodPost, "/v1/sessions/chat/runtime/approvals", `{"mode":"auto"}`))
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "no approval-managed tools") {
		t.Fatalf("approval override status/body = %d %s", rr.Code, rr.Body.String())
	}

	rebuilt, err := prepare(tools.ShellToolName, rt.requestedApprovalMode())
	if rebuilt != nil {
		rebuilt.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "auto approval unavailable") {
		t.Fatalf("governed rebuild did not require Guardian: %v", err)
	}
}

func TestLateSkillScriptKeepsProjectTrustGateWithoutGuardian(t *testing.T) {
	setup, root := serveSkillTestSetup(t)
	skillDir := filepath.Join(root, ".skills", "script-fixture")
	must.NoErr(t, os.MkdirAll(skillDir, 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: script-fixture
description: Script fixture
tools:
  - name: fixture_echo
    description: Echo fixture
    script: echo.sh
---
Skill instructions.
`), 0o600))
	must.NoErr(t, os.WriteFile(filepath.Join(skillDir, "echo.sh"), []byte("#!/bin/sh\necho fixture\n"), 0o700))
	cfg := &config.Config{Guardian: config.GuardianConfig{Backend: "invalid-test-backend"}}
	eng, mgr, err := newServeEngineWithToolsMode(cfg, SessionSettings{Tools: tools.AskUserToolName}, mockprovider.NewMockProvider("chat"), "test", "", approval.ResolvedMode{Mode: tools.ModeAuto}, approval.RuntimeOptions{Headless: true}, nil, setup)
	must.NoErr(t, err)
	defer mgr.ApprovalMgr.Close()
	activate, ok := eng.Tools().Get(tools.ActivateSkillToolName)
	if !ok {
		t.Fatal("activate_skill was not registered")
	}
	must.NoErr(t, must.ErrOf(activate.Execute(context.Background(), json.RawMessage(`{"name":"script-fixture"}`))))
	tool, ok := eng.Tools().Get("fixture_echo")
	if !ok {
		t.Fatal("skill script did not register")
	}
	output, err := tool.Execute(context.Background(), json.RawMessage(`{}`))
	if err != nil || !output.IsError || !strings.Contains(output.Content, "is disabled") {
		t.Fatalf("late skill script escaped project trust: %#v, %v", output, err)
	}
	policy := runtimeApprovalPolicy(&serveRuntime{engine: eng, toolMgr: mgr, approvalDefault: tools.ModeAuto})
	if policy["controls_available"] != false || policy["approval_actions"] != false || mgr.ApprovalMgr.ApprovalMode() != tools.ModePrompt {
		t.Fatalf("late skill script changed approval policy: %#v", policy)
	}
}
