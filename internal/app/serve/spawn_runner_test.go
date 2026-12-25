package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/agents"
	appmemory "github.com/term-llm/term-llm/internal/app/memory"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	bootstrap "github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func NewSpawnAgentRunner(cfg *config.Config, yoloMode bool, parentApprovalMgr *tools.ApprovalManager) (*SpawnAgentRunner, error) {
	return NewSpawnAgentRunnerWithStore(cfg, yoloMode, parentApprovalMgr, nil, "")
}

func (r *SpawnAgentRunner) buildRunRequest(ctx context.Context, agentName, prompt, childSessionID string, depth int, search bool, opts tools.SpawnAgentRunOptions) runpkg.Request {
	request := runpkg.ChildRunRequest{
		Kind:           runpkg.ChildRunSpawnAgent,
		AgentName:      agentName,
		Prompt:         prompt,
		ModelOverride:  opts.ModelOverride,
		BaseDir:        opts.BaseDir,
		ChildSessionID: opts.ChildSessionID,
		Depth:          depth,
		RemainingDepth: opts.RemainingDepth,
	}
	return r.buildChildExecutionRequest(ctx, request, childSessionID, search)
}

func (r *SpawnAgentRunner) setupAgentTools(cfg *config.Config, engine *engine.Engine, agent *agents.Agent, depth int, childSessionID string) (*tools.ToolManager, error) {
	remaining := agent.Spawn.MaxDepth
	if remaining <= 0 {
		remaining = tools.DefaultSpawnConfig().MaxDepth
	}
	return r.setupAgentToolsWithBudget(cfg, engine, agent, depth, childSessionID, remaining)
}

func (r *SpawnAgentRunner) setupAgentToolsWithBudget(cfg *config.Config, engine *engine.Engine, agent *agents.Agent, depth int, childSessionID string, remaining int) (*tools.ToolManager, error) {
	baseDir := r.currentBaseDir()
	settings, err := ResolveSettingsInDir(cfg, agent, CLIFlags{MemoryPaths: r.memoryPaths}, cfg.Ask.Provider, cfg.Ask.Model, cfg.Ask.Instructions, cfg.Ask.MaxTurns, tools.DefaultSubagentMaxTurns, baseDir)
	if err != nil {
		return nil, err
	}
	settings.SessionID = childSessionID
	settings.ExcludeTools = []string{tools.AskUserToolName}
	settings.Provider = strings.TrimSpace(cfg.DefaultProvider)
	settings.Model = strings.TrimSpace(bootstrap.ActiveModel(cfg))
	toolMgr, err := settings.SetupToolManager(cfg, engine)
	if err != nil || toolMgr == nil {
		return toolMgr, err
	}
	toolMgr.Registry.SetPlanStore(r.store)
	if r.yoloMode && r.parentApprovalMgr == nil {
		toolMgr.ApprovalMgr.SetApprovalMode(tools.ModeYolo)
	}
	if r.parentApprovalMgr != nil {
		if err := toolMgr.ApprovalMgr.SetParent(r.parentApprovalMgr); err != nil {
			return nil, fmt.Errorf("failed to set parent approval manager: %w", err)
		}
	}
	nested, err := wireSpawnAgentWithBudget(cfg, toolMgr, r.yoloMode, r.store, childSessionID, depth, &remaining, r.sessionStore, r.memoryPaths)
	if err != nil {
		return nil, err
	}
	if nested != nil {
		nested.SetChildRunObserver(r.currentChildRunObserver())
	}
	return toolMgr, nil
}

type capturingSpawnRunner struct {
	lastAgentName string
	lastPrompt    string
	lastDepth     int
	lastOptions   tools.SpawnAgentRunOptions
	catalogNames  []string
}

func (r *capturingSpawnRunner) ListSpawnAgentNames() ([]string, error) {
	return append([]string(nil), r.catalogNames...), nil
}

func (r *capturingSpawnRunner) ResolveSpawnAgent(name string) error {
	for _, candidate := range r.catalogNames {
		if candidate == name {
			return nil
		}
	}
	return errors.New("definition not found")
}

func (r *capturingSpawnRunner) RunAgent(ctx context.Context, agentName string, prompt string, depth int) (tools.SpawnAgentRunResult, error) {
	return r.RunAgentWithOptions(ctx, agentName, prompt, depth, tools.SpawnAgentRunOptions{})
}

func (r *capturingSpawnRunner) RunAgentWithCallback(ctx context.Context, agentName string, prompt string, depth int, callID string, cb tools.SubagentEventCallback) (tools.SpawnAgentRunResult, error) {
	return r.RunAgentWithCallbackAndOptions(ctx, agentName, prompt, depth, callID, cb, tools.SpawnAgentRunOptions{})
}

func (r *capturingSpawnRunner) RunAgentWithOptions(ctx context.Context, agentName string, prompt string, depth int, opts tools.SpawnAgentRunOptions) (tools.SpawnAgentRunResult, error) {
	r.lastAgentName = agentName
	r.lastPrompt = prompt
	r.lastDepth = depth
	r.lastOptions = opts
	return tools.SpawnAgentRunResult{Output: "ok"}, nil
}

func (r *capturingSpawnRunner) RunAgentWithCallbackAndOptions(ctx context.Context, agentName string, prompt string, depth int, callID string, cb tools.SubagentEventCallback, opts tools.SpawnAgentRunOptions) (tools.SpawnAgentRunResult, error) {
	return r.RunAgentWithOptions(ctx, agentName, prompt, depth, opts)
}

func TestSpawnRunnerDrainClosesRunAdmission(t *testing.T) {
	runner := &SpawnAgentRunner{}
	if !runner.beginRun() {
		t.Fatal("beginRun() rejected before shutdown")
	}

	drainErr := make(chan error, 1)
	go func() {
		drainErr <- runner.Drain(context.Background())
	}()

	waitForServeCondition(t, time.Second, func() bool {
		runner.runMu.Lock()
		defer runner.runMu.Unlock()
		return runner.draining
	}, "Drain() to close run admission")
	select {
	case err := <-drainErr:
		t.Fatalf("Drain() returned while a run was active: %v", err)
	default:
	}

	runner.endRun()
	select {
	case err := <-drainErr:
		must.NoErr(t, err, "Drain()")
	case <-time.After(time.Second):
		t.Fatal("Drain() did not return after the active run ended")
	}

	if runner.beginRun() {
		runner.endRun()
		t.Fatal("beginRun() accepted a run after Drain began")
	}
	_, err := runner.runChildInternal(context.Background(), runpkg.ChildRunRequest{}, nil)
	if !errors.Is(err, errSpawnAgentRunnerDraining) {
		t.Fatalf("runChildInternal() error = %v, want %v", err, errSpawnAgentRunnerDraining)
	}
}

func TestSpawnRunnerDrainContendsWithRunAdmission(t *testing.T) {
	const workers = 32

	runner := &SpawnAgentRunner{}
	if !runner.beginRun() {
		t.Fatal("beginRun() rejected before shutdown")
	}

	start := make(chan struct{})
	rejected := make(chan struct{}, workers)
	for range workers {
		go func() {
			<-start
			for runner.beginRun() {
				runtime.Gosched()
				runner.endRun()
			}
			rejected <- struct{}{}
		}()
	}

	drainErr := make(chan error, 1)
	go func() {
		<-start
		drainErr <- runner.Drain(context.Background())
	}()
	close(start)

	for range workers {
		select {
		case <-rejected:
		case <-time.After(time.Second):
			runner.endRun()
			t.Fatal("timed out waiting for run admission to close")
		}
	}

	select {
	case err := <-drainErr:
		t.Fatalf("Drain() returned while the initial run was active: %v", err)
	default:
	}
	runner.endRun()
	select {
	case err := <-drainErr:
		must.NoErr(t, err, "Drain()")
	case <-time.After(time.Second):
		t.Fatal("Drain() did not return after all admitted runs ended")
	}
}

func TestSpawnRunnerCatalogReturnsValidatedRegistryLookupKeys(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	root := t.TempDir()
	writeAgent := func(dir, body string) {
		t.Helper()
		path := filepath.Join(root, dir)
		must.NoErr(t, os.MkdirAll(path, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(path, "agent.yaml"), []byte(body), 0o644))
	}
	writeAgent("lookup-key", "name: Display Name\ndescription: valid\n")
	writeAgent("name with spaces", "name: Name With Spaces\ndescription: valid\n")
	writeAgent("invalid", "name: invalid\ntools:\n  enabled: [shell]\n  disabled: [read_file]\n")
	writeAgent("malformed", "name: [unterminated\n")

	registry, err := agents.NewRegistry(agents.RegistryConfig{UseBuiltin: false, SearchPaths: []string{root}})
	must.NoErr(t, err)
	runner := &SpawnAgentRunner{registry: registry}
	names, err := runner.ListSpawnAgentNames()
	must.NoErr(t, err)
	if len(names) != 2 || names[0] != "lookup-key" || names[1] != "name with spaces" {
		t.Fatalf("catalog names = %#v, want validated registry lookup keys", names)
	}
	must.NoErr(t, runner.ResolveSpawnAgent("lookup-key"), "ResolveSpawnAgent(valid)")
	must.NoErr(t, runner.ResolveSpawnAgent("name with spaces"), "ResolveSpawnAgent(spaced lookup key)")
	if err := runner.ResolveSpawnAgent("Display Name"); err == nil {
		t.Fatal("YAML display name unexpectedly acted as a registry alias")
	}
	if err := runner.ResolveSpawnAgent("invalid"); err == nil || !strings.Contains(err.Error(), "invalid agent") {
		t.Fatalf("ResolveSpawnAgent(invalid) = %v", err)
	}
}

func TestCompleteChildAgentUsesOutputToolAndRunsHookInChildDirectory(t *testing.T) {
	baseDir := t.TempDir()
	outputTool := tools.NewSetOutputTool("set_commit_message", "message", "Set the commit message", nil)
	args, err := json.Marshal(map[string]string{"message": "feat: show isolated skill output"})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(outputTool.Execute(context.Background(), args)))
	engine := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	engine.RegisterTool(outputTool)
	agent := &agents.Agent{
		OutputTool: agents.OutputToolConfig{Name: "set_commit_message", Param: "message"},
		OnComplete: "cat > child-output.txt",
	}

	output, err := completeChildAgent(agent, runpkg.Result{Engine: engine, Response: "ignored prose"}, "streamed prose", baseDir, false)
	must.NoErr(t, err, "completeChildAgent() error")
	if output != "feat: show isolated skill output" {
		t.Fatalf("output = %q, want captured output-tool value", output)
	}
	written, err := os.ReadFile(filepath.Join(baseDir, "child-output.txt"))
	must.NoErr(t, err, "read on_complete output")
	if string(written) != output {
		t.Fatalf("on_complete input = %q, want %q", written, output)
	}
}

func TestSpawnRunnerChildUsesRequestedCWD(t *testing.T) {
	fixture := newChildRunFixture(t, false)
	childDir := t.TempDir()
	result, err := fixture.env.runtime.spawnRunner.RunAgentWithCallbackAndOptions(fixture.ctx, "drill-child", shortDebugChildPrompt, 0, "cwd-child", nil, tools.SpawnAgentRunOptions{BaseDir: childDir})
	must.NoErr(t, err)
	child, err := fixture.store.Get(fixture.ctx, result.SessionID)
	must.NoErr(t, err)
	if child.CWD != childDir {
		t.Fatalf("persisted child CWD=%q, want %q", child.CWD, childDir)
	}
}

func TestSpawnRunnerBuildRunRequestInheritsParentBaseDir(t *testing.T) {
	runner := &SpawnAgentRunner{}
	runner.SetBaseDir("  /tmp/parent-worktree  ")

	req := runner.buildRunRequest(context.Background(), "reviewer", "review this", "child-session", 1, false, tools.SpawnAgentRunOptions{})
	if req.Cwd != "/tmp/parent-worktree" {
		t.Fatalf("Cwd = %q, want inherited parent BaseDir", req.Cwd)
	}
}

func TestSpawnRunnerBuildRunRequestUsesCurrentParentContext(t *testing.T) {
	baseDir := "/tmp/first-worktree"
	runner := &SpawnAgentRunner{parentSessionID: "stale-parent"}
	runner.SetBaseDirFunc(func() string { return baseDir })

	baseDir = "/tmp/current-worktree"
	ctx := core.ContextWithSessionID(context.Background(), "current-parent")
	req := runner.buildRunRequest(ctx, "reviewer", "review this", "child-session", 1, false, tools.SpawnAgentRunOptions{})
	if req.Cwd != "/tmp/current-worktree" {
		t.Fatalf("Cwd = %q, want current parent BaseDir", req.Cwd)
	}
	if req.ParentSessionID != "current-parent" {
		t.Fatalf("ParentSessionID = %q, want current context session", req.ParentSessionID)
	}
}

func TestSpawnRunnerBuildRunRequestFallsBackToConfiguredContext(t *testing.T) {
	runner := &SpawnAgentRunner{parentSessionID: "configured-parent"}
	runner.SetBaseDir("/tmp/configured-worktree")
	runner.SetBaseDirFunc(func() string { return "" })

	req := runner.buildRunRequest(context.Background(), "reviewer", "review this", "child-session", 1, false, tools.SpawnAgentRunOptions{})
	if req.Cwd != "/tmp/configured-worktree" {
		t.Fatalf("Cwd = %q, want configured BaseDir fallback", req.Cwd)
	}
	if req.ParentSessionID != "configured-parent" {
		t.Fatalf("ParentSessionID = %q, want configured parent fallback", req.ParentSessionID)
	}
}

func TestWireSpawnAgentRunnerTracksToolManagerBaseDir(t *testing.T) {
	first := t.TempDir()
	current := t.TempDir()
	cfg := &config.Config{}
	toolMgr, err := tools.NewToolManager(&tools.ToolConfig{Enabled: []string{tools.SpawnAgentToolName}}, cfg)
	must.NoErr(t, err, "NewToolManager")
	must.NoErr(t, toolMgr.SetBaseDir(first), "SetBaseDir first")
	sessionStore := appruntime.SessionStoreOverrides{NoSession: true, DBPath: "sessions.db"}
	paths := appmemory.Paths{DBPath: "memory.db", DefaultDBPath: "default.db"}
	runner, err := WireSpawnAgentRunnerWithInputs(cfg, toolMgr, false, nil, "parent-session", 0, sessionStore, paths)
	must.NoErr(t, err, "WireSpawnAgentRunnerWithInputs")
	if runner.sessionStore != sessionStore || runner.memoryPaths != paths {
		t.Fatalf("runtime inputs = %#v / %#v, want %#v / %#v", runner.sessionStore, runner.memoryPaths, sessionStore, paths)
	}
	must.NoErr(t, toolMgr.SetBaseDir(current), "SetBaseDir current")

	req := runner.buildRunRequest(context.Background(), "reviewer", "review this", "child-session", 1, false, tools.SpawnAgentRunOptions{})
	if req.Cwd != current {
		t.Fatalf("Cwd = %q, want current tool manager BaseDir %q", req.Cwd, current)
	}
}

func TestSpawnRunnerSetupAgentToolsUsesCurrentBaseDir(t *testing.T) {
	first := t.TempDir()
	current := t.TempDir()
	runner := &SpawnAgentRunner{cfg: &config.Config{}}
	runner.SetBaseDir(first)
	runner.SetBaseDirFunc(func() string { return current })
	engine := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	agent := &agents.Agent{
		Name:  "parent",
		Tools: agents.ToolsConfig{Enabled: []string{tools.SpawnAgentToolName}},
	}

	toolMgr, err := runner.setupAgentTools(runner.cfg, engine, agent, 0, "child-session")
	must.NoErr(t, err, "setupAgentTools() error")
	if got := toolMgr.BaseDir(); got != current {
		t.Fatalf("BaseDir = %q, want current BaseDir %q", got, current)
	}
}

func TestSpawnRunnerNestedDeveloperCanDelegateWithinParentBudget(t *testing.T) {
	cfg := &config.Config{}
	runner := &SpawnAgentRunner{cfg: cfg}
	engine := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	developer := &agents.Agent{
		Name:  "developer",
		Tools: agents.ToolsConfig{Enabled: []string{tools.SpawnAgentToolName}},
		Spawn: agents.SpawnConfig{MaxDepth: 1, AllowedAgents: []string{"codebase"}},
	}
	// A top-level parent with two levels left spawned this developer at depth 1.
	toolMgr, err := runner.setupAgentToolsWithBudget(cfg, engine, developer, 1, "developer-session", 1)
	must.NoErr(t, err, "setupAgentTools() error")
	spawnTool := toolMgr.GetSpawnAgentTool()
	if spawnTool == nil {
		t.Fatal("developer spawn_agent tool missing")
	}
	capture := &capturingSpawnRunner{}
	spawnTool.SetRunner(capture)
	out, err := spawnTool.Execute(context.Background(), json.RawMessage(`{"agent_name":"codebase","prompt":"inspect"}`))
	must.NoErr(t, err)
	if capture.lastAgentName != "codebase" {
		t.Fatalf("developer could not spawn codebase: output=%q", out.Content)
	}
	if capture.lastDepth != 2 {
		t.Fatalf("child absolute depth = %d, want 2", capture.lastDepth)
	}
}

func TestSpawnRunnerCarriesBudgetThroughChildRequest(t *testing.T) {
	budget := 0
	runner := &SpawnAgentRunner{}
	request := runner.buildRunRequest(context.Background(), "developer", "task", "child", 2, false, tools.SpawnAgentRunOptions{RemainingDepth: &budget})
	if request.Depth != 2 || request.RemainingDepth == nil || *request.RemainingDepth != 0 {
		t.Fatalf("child execution depth/budget = %d/%v", request.Depth, request.RemainingDepth)
	}
}

func TestSpawnRunnerSetupAgentToolsPropagatesAgentModels(t *testing.T) {
	cfg := &config.Config{}
	runner := &SpawnAgentRunner{cfg: cfg}
	engine := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	agent := &agents.Agent{
		Name: "parent",
		Tools: agents.ToolsConfig{
			Enabled: []string{tools.SpawnAgentToolName},
		},
		Spawn: agents.SpawnConfig{
			AgentModels: map[string]string{
				"codebase": "fast",
			},
		},
	}

	toolMgr, err := runner.setupAgentTools(cfg, engine, agent, 0, "child-session")
	must.NoErr(t, err, "setupAgentTools() error")
	spawnTool := toolMgr.GetSpawnAgentTool()
	if spawnTool == nil {
		t.Fatal("spawn_agent tool was not enabled")
	}

	capturingRunner := &capturingSpawnRunner{}
	spawnTool.SetRunner(capturingRunner)
	out, err := spawnTool.Execute(context.Background(), json.RawMessage(`{"agent_name":"codebase","prompt":"inspect"}`))
	must.NoErr(t, err, "spawn_agent Execute() error")
	if capturingRunner.lastOptions.ModelOverride != "fast" {
		t.Fatalf("ModelOverride = %q, want fast (output %q)", capturingRunner.lastOptions.ModelOverride, out.Content)
	}
}

func TestSubagentUsageEventRetainsCacheCounters(t *testing.T) {
	event := subagentEventFromLLM(core.Event{Type: core.EventUsage, Use: &core.Usage{InputTokens: 11, OutputTokens: 7, CachedInputTokens: 13, CacheWriteTokens: 5}})
	if event.Type != tools.SubagentEventUsage || event.InputTokens != 11 || event.OutputTokens != 7 || event.CachedInputTokens != 13 || event.CacheWriteTokens != 5 {
		t.Fatalf("child usage event = %+v", event)
	}
}

func TestSpawnRunnerPicksUpAgentFilesSavedByWeb(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Cleanup(SwapProcessSessionInputs(NewSessionInputCoordinator()))
	cfg := &config.Config{}
	// This is the runner attached to a different, already open parent chat.
	runner, err := NewSpawnAgentRunnerWithStore(cfg, false, nil, nil, "parent")
	must.NoErr(t, err)
	srv := &serveServer{cfg: serveServerConfig{ui: true, basePath: "/chat"}, cfgRef: cfg}
	t.Cleanup(srv.closeEventBroker)
	files := func(version string) map[string]map[string]any {
		return map[string]map[string]any{
			"agent.yaml": {"data": []byte("name: ada\ndescription: " + version + "\ninclude: [voice.md]\n")},
			"system.md":  {"data": []byte("prompt " + version)},
			"voice.md":   {"data": []byte("voice " + version)},
		}
	}
	saveAgentRefreshFixture(t, srv, "create", files("one"))
	if names, err := runner.ListSpawnAgentNames(); err != nil || len(names) != 1 || names[0] != "ada" {
		t.Fatalf("spawnable agents = %v, %v", names, err)
	}
	first, err := runner.resolveSpawnAgent("ada")
	must.NoErr(t, err)
	saveAgentRefreshFixture(t, srv, "update", files("two"))
	second, err := runner.resolveSpawnAgent("ada")
	must.NoErr(t, err)
	if second.Description != "two" || second.SystemPrompt != "prompt two\n\n---\n\nvoice two" {
		t.Fatalf("next spawn used %q / %q", second.Description, second.SystemPrompt)
	}
	if first.Description != "one" || first.SystemPrompt != "prompt one\n\n---\n\nvoice one" {
		t.Fatal("the save mutated an already-running child definition")
	}
}
