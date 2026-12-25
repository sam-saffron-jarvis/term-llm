package serve

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCmdRunnerUnboundRemoteSettingsRejectAmbientCWD(t *testing.T) {
	runner := newCmdRunner(&config.Config{}, cmdRunnerOptions{}).(*cmdRunner)
	for _, platform := range []string{runpkg.PlatformWeb, runpkg.PlatformTelegram} {
		t.Run(platform, func(t *testing.T) {
			settings, err := runner.resolveSettings(&config.Config{}, nil, runpkg.Request{Platform: platform}, "")
			must.NoErr(t, err)
			if settings.BaseDir != "" || settings.ShellWorkingDir != "" || !settings.RequireExplicitWorkingDir || settings.PrimaryWorkspace != "" {
				t.Fatalf("unbound remote settings = %#v", settings)
			}
		})
	}

	bound := t.TempDir()
	settings, err := runner.resolveSettings(&config.Config{}, nil, runpkg.Request{Platform: runpkg.PlatformWeb, Cwd: bound}, "")
	must.NoErr(t, err)
	if settings.BaseDir != bound || settings.ShellWorkingDir != bound || settings.PrimaryWorkspace != bound || settings.RequireExplicitWorkingDir {
		t.Fatalf("explicitly bound web settings = %#v", settings)
	}
	local, err := runner.resolveSettings(&config.Config{}, nil, runpkg.Request{Platform: runpkg.PlatformConsole}, "")
	must.NoErr(t, err)
	if local.BaseDir == "" || local.ShellWorkingDir == "" || local.PrimaryWorkspace == "" || local.RequireExplicitWorkingDir {
		t.Fatalf("local settings lost cwd compatibility = %#v", local)
	}
}

func TestCmdRunnerResolveSettingsUsesRequestWorkingDir(t *testing.T) {
	workingDir := newEmptyGitRepoForTest(t)
	const marker = "instructions-from-current-worktree"
	must.NoErr(t, os.WriteFile(filepath.Join(workingDir, "AGENTS.md"), []byte(marker), 0o644), "write AGENTS.md")

	runner := newCmdRunner(&config.Config{}, cmdRunnerOptions{}).(*cmdRunner)
	settings, err := runner.resolveSettings(&config.Config{}, &agents.Agent{
		Name:         "reviewer",
		SystemPrompt: "review system prompt",
		AgentsMd:     "true",
	}, runpkg.Request{Platform: runpkg.PlatformConsole, Cwd: workingDir}, "")
	must.NoErr(t, err, "resolveSettings")
	if !strings.Contains(settings.SystemPrompt, marker) {
		t.Fatalf("SystemPrompt does not contain request-directory instructions %q: %q", marker, settings.SystemPrompt)
	}
	if settings.BaseDir != workingDir || settings.ShellWorkingDir != workingDir {
		t.Fatalf("BaseDir/ShellWorkingDir = %q/%q, want %q", settings.BaseDir, settings.ShellWorkingDir, workingDir)
	}
	if settings.PrimaryWorkspace != workingDir {
		t.Fatalf("PrimaryWorkspace = %q, want request directory %q", settings.PrimaryWorkspace, workingDir)
	}
	if len(settings.ReadDirs) != 0 || len(settings.WriteDirs) != 0 {
		t.Fatalf("ReadDirs/WriteDirs = %#v/%#v, primary must remain separate from static allowlists", settings.ReadDirs, settings.WriteDirs)
	}
}

func TestCmdRunnerPrepareUsesRequestWorkingDirForSkills(t *testing.T) {
	workingDir := t.TempDir()
	skillDir := filepath.Join(workingDir, ".skills", "worktree-skill")
	must.NoErr(t, os.MkdirAll(skillDir, 0o755), "create skill directory")
	must.NoErr(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("---\nname: worktree-skill\ndescription: Skill from current worktree\n---\nInstructions.\n"), 0o644), "write skill")
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers: map[string]config.ProviderConfig{
			"mock": {Model: "mock-model"},
		},
		Skills: config.SkillsConfig{
			Enabled:              true,
			AutoInvoke:           true,
			IncludeProjectSkills: true,
			MetadataBudgetTokens: 1000,
			MaxVisibleSkills:     10,
		},
	}
	runner := newCmdRunner(cfg, cmdRunnerOptions{}).(*cmdRunner)
	env, err := runner.prepare(context.Background(), runpkg.Request{
		Platform:         runpkg.PlatformConsole,
		Messages:         []core.Message{core.UserText("hello")},
		ProviderInstance: mockprovider.NewMockProvider("mock"),
		Cwd:              workingDir,
		DeferSession:     true,
	}, eventSinkFunc(nil))
	must.NoErr(t, err, "prepare")
	defer env.Close()
	if !strings.Contains(env.settings.SystemPrompt, "worktree-skill") {
		t.Fatalf("SystemPrompt does not contain request-directory skill: %q", env.settings.SystemPrompt)
	}
}

func TestCmdRunnerPreparePropagatesWorkingDirToLLMRequest(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers: map[string]config.ProviderConfig{
			"mock": {Model: "mock-model"},
		},
	}
	provider := mockprovider.NewMockProvider("mock")
	runner := newCmdRunner(cfg, cmdRunnerOptions{}).(*cmdRunner)
	workingDir := t.TempDir()

	env, err := runner.prepare(context.Background(), runpkg.Request{
		Platform:         runpkg.PlatformConsole,
		Messages:         []core.Message{core.UserText("hello")},
		ProviderInstance: provider,
		Cwd:              workingDir,
		DeferSession:     true,
	}, eventSinkFunc(nil))
	must.NoErr(t, err, "prepare")
	defer env.Close()

	if env.llmReq.WorkingDir != workingDir {
		t.Fatalf("llm request WorkingDir = %q, want %q", env.llmReq.WorkingDir, workingDir)
	}
}

func TestCmdRunnerEnsureRunSessionUsesExplicitPrimaryWorkspace(t *testing.T) {
	provider := mockprovider.NewMockProvider("mock")
	runner := newCmdRunner(&config.Config{}, cmdRunnerOptions{}).(*cmdRunner)
	store := newServeRuntimeTestStore()
	workingDir := t.TempDir()

	sess, err := runner.ensureRunSession(
		context.Background(),
		store,
		runpkg.Request{Platform: runpkg.PlatformConsole, SessionID: "working-dir-session"},
		provider,
		"mock",
		"mock-model",
		"",
		SessionSettings{BaseDir: workingDir, PrimaryWorkspace: workingDir},
	)
	must.NoErr(t, err, "ensureRunSession")
	if sess == nil {
		t.Fatal("ensureRunSession returned nil")
	}
	if sess.CWD != workingDir {
		t.Fatalf("session CWD = %q, want %q", sess.CWD, workingDir)
	}
}

type cmdRunnerCreateFailureStore struct {
	session.Store
	createErr        error
	concurrentCreate *session.Session
}

func (s *cmdRunnerCreateFailureStore) Create(ctx context.Context, _ *session.Session) error {
	if s.concurrentCreate != nil {
		_ = s.Store.Create(ctx, s.concurrentCreate)
	}
	return s.createErr
}

func TestCmdRunnerPersistedSessionCreateFailure(t *testing.T) {
	createErr := errors.New("session database is read-only")
	tests := []struct {
		name             string
		concurrentCreate bool
		wantErr          bool
	}{
		{name: "unrecovered failure", wantErr: true},
		{name: "concurrent create is recovered", concurrentCreate: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			const sessionID = "persisted-job-session"
			baseStore := newServeRuntimeTestStore()
			store := &cmdRunnerCreateFailureStore{Store: baseStore, createErr: createErr}
			if tc.concurrentCreate {
				store.concurrentCreate = &session.Session{
					ID:       sessionID,
					Provider: "mock",
					Model:    "mock-model",
					Status:   session.StatusActive,
				}
			}
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("ok")
			cfg := &config.Config{
				DefaultProvider: "mock",
				Providers: map[string]config.ProviderConfig{
					"mock": {Model: "mock-model"},
				},
			}
			runner := newCmdRunner(cfg, cmdRunnerOptions{Store: store}).(*cmdRunner)
			includeConfiguredTools := false

			result, err := runner.Run(context.Background(), runpkg.Request{
				Platform:               runpkg.PlatformJob,
				Prompt:                 "run the job",
				SessionID:              sessionID,
				Persist:                true,
				ProviderInstance:       provider,
				Cwd:                    t.TempDir(),
				IncludeConfiguredTools: &includeConfiguredTools,
			}, nil)

			if tc.wantErr {
				if !errors.Is(err, createErr) {
					t.Fatalf("Run() error = %v, want wrapped %v", err, createErr)
				}
				if requests := provider.RecordedRequests(); len(requests) != 0 {
					t.Fatalf("provider requests = %d, want 0", len(requests))
				}
				if result.SessionID != "" || result.Provider != "" || result.Model != "" || result.Response != "" || result.Engine != nil || result.ProviderInstance != nil || result.Progressive != nil {
					t.Fatalf("Run() result = %+v, want zero result", result)
				}
				return
			}

			must.NoErr(t, err, "Run() error")
			if requests := provider.RecordedRequests(); len(requests) != 1 {
				t.Fatalf("provider requests = %d, want 1", len(requests))
			}
			if result.Response != "ok" {
				t.Fatalf("Run() response = %q, want %q", result.Response, "ok")
			}
		})
	}
}

func TestCmdRunnerPrepareUsesBorrowedEngineProvider(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers: map[string]config.ProviderConfig{
			"mock": {Model: "mock-model"},
		},
	}
	provider := mockprovider.NewMockProvider("mock")
	engine := appruntime.NewEngine(provider, cfg)
	runner := newCmdRunner(cfg, cmdRunnerOptions{}).(*cmdRunner)

	env, err := runner.prepare(context.Background(), runpkg.Request{
		Platform:         runpkg.PlatformConsole,
		Messages:         []core.Message{core.UserText("hello")},
		Engine:           engine,
		ProviderInstance: provider,
		DeferSession:     true,
	}, eventSinkFunc(nil))
	must.NoErr(t, err, "prepare")
	defer env.Close()

	if env.engine != engine {
		t.Fatal("prepare did not reuse borrowed engine")
	}
	if env.provider != provider {
		t.Fatal("prepare did not reuse borrowed provider")
	}
	if env.runtime == nil || !env.runtime.skipProviderCleanup {
		t.Fatal("borrowed provider should skip runtime provider cleanup")
	}
	if !env.runtime.borrowedEngine {
		t.Fatal("borrowed engine should preserve provider conversation state")
	}
}

// cmdRunnerDiscoveryPlanner stands in for a connected MCP planner: its schema
// is deliberately absent from the engine's static registry.
type cmdRunnerDiscoveryPlanner struct {
	core.ToolSurfacePlanner
}

func (*cmdRunnerDiscoveryPlanner) BeginRun(_ context.Context, _ core.Provider, req *core.Request, _ string) (string, error) {
	req.Tools = append(req.Tools, core.ToolSpec{Name: "mcp_status", Description: "Read MCP status", Schema: map[string]any{"type": "object"}})
	return "", nil
}

func (*cmdRunnerDiscoveryPlanner) PrepareTurn(context.Context, core.Provider, *core.Request, string, int, int) (string, error) {
	return "", nil
}

func (*cmdRunnerDiscoveryPlanner) EndRun(string) {}

func TestCmdRunnerBorrowedEngineDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name              string
		configuredTools   bool
		configuredServer  bool
		explicitDiscovery bool
		wantTool          bool
	}{
		{name: "ask handoff", explicitDiscovery: true, wantTool: true},
		{name: "auxiliary request stays tool free"},
		{name: "configured MCP still enables discovery", configuredTools: true, configuredServer: true, wantTool: true},
		{name: "borrowed selection enables discovery without reading config", configuredTools: true, wantTool: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connections := map[string]mcp.ServerConfig{}
			if tc.configuredServer {
				connections["already-connected"] = mcp.ServerConfig{Command: "must-not-start"}
			}
			writeServeMCPConfig(t, connections)
			cfg := &config.Config{DefaultProvider: "mock", Providers: map[string]config.ProviderConfig{"mock": {Model: "mock-model"}}}
			provider := mockprovider.NewMockProvider("mock").AddTextResponse("ok")
			engine := appruntime.NewEngine(provider, cfg)
			engine.SetToolSurfacePlanner(&cmdRunnerDiscoveryPlanner{})
			runner := newCmdRunner(cfg, cmdRunnerOptions{}).(*cmdRunner)
			must.NoErr(t, must.ErrOf(runner.Run(context.Background(), runpkg.Request{
				Platform:               runpkg.PlatformConsole,
				Messages:               []core.Message{core.UserText("check status")},
				Engine:                 engine,
				ProviderInstance:       provider,
				Cwd:                    t.TempDir(),
				DeferSession:           true,
				MCP:                    "already-connected",
				NoSearch:               true,
				IncludeConfiguredTools: &tc.configuredTools,
				EnableToolDiscovery:    tc.explicitDiscovery,
			}, nil)))
			requests := provider.RecordedRequests()
			if len(requests) != 1 {
				t.Fatalf("provider requests = %d, want 1", len(requests))
			}
			found := false
			for _, tool := range requests[0].Tools {
				found = found || tool.Name == "mcp_status"
			}
			if found != tc.wantTool {
				t.Fatalf("MCP tool visible = %v, want %v; provider tools = %+v", found, tc.wantTool, requests[0].Tools)
			}
			if !tc.configuredTools {
				wantCount := 0
				if tc.wantTool {
					wantCount = 1
				}
				if len(requests[0].Tools) != wantCount {
					t.Fatalf("unexpected configured tools: %+v", requests[0].Tools)
				}
			}
		})
	}
}
