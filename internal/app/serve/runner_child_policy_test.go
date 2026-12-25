package serve

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestSpawnAgentExcludesAskUserFromChildRequests(t *testing.T) {
	for _, tt := range []struct{ name, enabled, extraConfig string }{
		{"explicit", "ask_user, spawn_agent", ""},
		{"all", "all", ""},
		{"wildcard", `"*"`, ""},
		{"output tool collision", "all", "output_tool:\n  name: ask_user\n"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, observer := newChildAskUserToolFixture(t, tt.enabled, tt.extraConfig)
			parent := mockprovider.NewMockProvider("debug").AddToolCall("spawn-child", tools.SpawnAgentToolName, map[string]any{
				"agent_name": "drill-child", "prompt": "child task", "wait": 20,
			}).AddTextResponse("parent result")
			child := mockprovider.NewMockProvider("debug").AddToolCall("spawn-grandchild", tools.SpawnAgentToolName, map[string]any{
				"agent_name": "drill-child", "prompt": "grandchild task", "wait": 20,
			}).AddTextResponse("child result")
			grandchild := mockprovider.NewMockProvider("debug").AddTextResponse("grandchild result")
			observer.providers = map[string]*mockprovider.MockProvider{"child task": child, "grandchild task": grandchild}
			runner := newCmdRunner(f.env.cfg, cmdRunnerOptions{
				Store: f.store, Tools: "ask_user,spawn_agent", ToolsSet: true, ChildRunObserver: observer,
			})
			must.NoErr(t, must.ErrOf(runner.Run(t.Context(), runpkg.Request{
				Platform: runpkg.PlatformWeb, SessionID: f.parent.ID, Persist: true,
				Cwd: t.TempDir(), Prompt: "parent task", ProviderInstance: parent,
			}, nil)))
			assertAskUserProviderRequests(t, parent, true)
			assertAskUserProviderRequests(t, child, false)
			assertAskUserProviderRequests(t, grandchild, false)
		})
	}
}

func TestDirectIsolatedSkillKeepsAskUser(t *testing.T) {
	f, observer := newChildAskUserToolFixture(t, "all", "")
	mock := mockprovider.NewMockProvider("debug").AddTextResponse("skill result")
	observer.providers = map[string]*mockprovider.MockProvider{"skill task": mock}
	runner := f.env.runtime.spawnRunner
	runner.SetChildRunObserver(observer)
	must.NoErr(t, must.ErrOf(runner.RunChild(t.Context(), runpkg.ChildRunRequest{
		Kind: runpkg.ChildRunIsolatedSkill, AgentName: "drill-child", Prompt: "skill task",
		ParentSessionID: f.parent.ID, Depth: 1, Skill: &runpkg.SkillRunMetadata{Name: "probe"},
	}, nil)))
	assertAskUserProviderRequests(t, mock, true)
}

func newChildAskUserToolFixture(t *testing.T, enabled, extraConfig string) (*childRunFixture, *childAskUserToolObserver) {
	t.Helper()
	f := newChildRunFixture(t, true)
	f.srv.responseRuns = newServeResponseRunManager()
	t.Cleanup(f.srv.responseRuns.Close)
	manifest := fmt.Sprintf("name: drill-child\nmodel: debug:fast\nskills: none\nmax_turns: 4\ntools:\n  enabled: [%s]\nspawn:\n  max_depth: 3\n%s", enabled, extraConfig)
	must.NoErr(t, os.WriteFile(filepath.Join(f.env.cfg.Agents.SearchPaths[0], "drill-child", "agent.yaml"), []byte(manifest), 0o644))
	return f, &childAskUserToolObserver{host: f.srv.ensureChildRuns()}
}

func assertAskUserProviderRequests(t *testing.T, provider *mockprovider.MockProvider, askUser bool) {
	t.Helper()
	requests := provider.RecordedRequests()
	if len(requests) == 0 {
		t.Fatal("provider was not called")
	}
	for _, request := range requests {
		if got := slices.ContainsFunc(request.Tools, func(spec core.ToolSpec) bool { return spec.Name == tools.AskUserToolName }); got != askUser {
			t.Errorf("session %s: ask_user in provider request = %v, want %v", request.SessionID, got, askUser)
		}
	}
	gotGuidance := slices.ContainsFunc(requests[0].Messages, func(msg core.Message) bool {
		return msg.Role == core.RoleSystem && strings.Contains(core.MessageText(msg), delegatedUserQuestions)
	})
	if gotGuidance == askUser {
		t.Errorf("session %s: delegated question guidance = %v, want %v", requests[0].SessionID, gotGuidance, !askUser)
	}
}

type childAskUserToolObserver struct {
	host      childRunObserver
	providers map[string]*mockprovider.MockProvider
}

func (o *childAskUserToolObserver) ChildRunStarted(info childRunInfo) childRunSession {
	return &childAskUserToolSession{childRunSession: o.host.ChildRunStarted(info), provider: o.providers[info.Prompt]}
}

type childAskUserToolSession struct {
	childRunSession
	provider core.Provider
}

func (s *childAskUserToolSession) Execute(ctx context.Context, env *PreparedRun, sink runpkg.EventSink) (runpkg.Result, error) {
	// Substitute only the test provider after the real SpawnAgentRunner and
	// cmdRunner have resolved the request and registered the child's tools.
	env.runtime.provider = s.provider
	env.runtime.engine = engine.NewEngine(s.provider, env.Engine().Tools())
	return s.childRunSession.Execute(ctx, env, sink)
}

func TestSetupToolManagerExcludesAutoToolsBeforeRegistration(t *testing.T) {
	eng := engine.NewEngine(mockprovider.NewMockProvider("mock"), nil)
	settings := SessionSettings{
		AutoTools:    []string{tools.AskUserToolName, tools.ReadFileToolName},
		ExcludeTools: []string{tools.AskUserToolName},
	}
	mgr, err := settings.SetupToolManager(&config.Config{}, eng)
	must.NoErr(t, err)
	defer mgr.ApprovalMgr.Close()
	if _, exists := mgr.Registry.Get(tools.AskUserToolName); exists {
		t.Fatal("excluded auto tool was registered with the tool manager")
	}
	if _, exists := eng.Tools().Get(tools.AskUserToolName); exists {
		t.Fatal("excluded auto tool was registered with the engine")
	}
	if _, exists := eng.Tools().Get(tools.ReadFileToolName); !exists {
		t.Fatal("unrelated auto tool was not registered")
	}
}
