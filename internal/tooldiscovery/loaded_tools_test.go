package tooldiscovery

import (
	"encoding/json"
	"os"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	internalmcp "github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// discoveryProcess is what one term-llm process has for the sessions in records.
type discoveryProcess struct {
	*Planner
	t        *testing.T
	provider core.Provider
}

// startDiscoveryProcess connects the given servers, each with 25 tools.
func startDiscoveryProcess(t *testing.T, records *testutil.SessionRecords, maxActive int, provider core.Provider, servers ...string) *discoveryProcess {
	t.Helper()
	child := internalmcp.ServerConfig{Command: os.Args[0], Env: map[string]string{discoveryTestServerEnv: "1"}}
	manager := internalmcp.NewManagerWithConfig(&internalmcp.Config{Servers: map[string]internalmcp.ServerConfig{"alpha": child, "beta": child}})
	t.Cleanup(manager.StopAll)
	eng := engine.NewEngine(provider, nil)
	eng.SetSessionRecords(records)
	planner, err := NewPlanner(config.ToolDiscoveryConfig{Mode: "deferred", MaxActiveTools: maxActive}, manager, eng)
	must.NoErr(t, err)
	process := &discoveryProcess{planner, t, provider}
	process.connect(servers...)
	return process
}

func (p *discoveryProcess) connect(servers ...string) {
	p.t.Helper()
	if failures := p.manager.Ensure(p.t.Context(), servers); len(failures) > 0 {
		p.t.Fatal(failures)
	}
}

// run starts a session's next turn, loads the named tools and returns what the
// request after that offers.
func (p *discoveryProcess) run(session string, load ...string) []string {
	p.t.Helper()
	req := core.Request{SessionID: session, MaxTurns: 5}
	must.NoErr(p.t, must.ErrOf(p.BeginRun(p.t.Context(), p.provider, &req, "run")))
	defer p.EndRun("run")
	for _, name := range load {
		args, _ := json.Marshal(map[string]any{"tool_names": []string{name}})
		must.NoErr(p.t, must.ErrOf((&SearchTool{planner: p.Planner}).Execute(core.ContextWithToolRunID(p.t.Context(), "run"), args)))
	}
	must.NoErr(p.t, must.ErrOf(p.PrepareTurn(p.t.Context(), p.provider, &req, "run", 1, 5)))
	return slices.DeleteFunc(toolNames(req.Tools), func(name string) bool { return name == ToolSearchName })
}

func (p *discoveryProcess) want(step string, got []string, want ...string) {
	p.t.Helper()
	if !slices.Equal(got, want) {
		p.t.Fatalf("%s: offered %v, want %v", step, got, want)
	}
}

func TestLoadedToolsSurviveRestart(t *testing.T) {
	t.Parallel()
	const special, first, second = "alpha__special_action", "beta__realistic_operation_01", "alpha__realistic_operation_02"
	records, provider := &testutil.SessionRecords{}, mockprovider.NewMockProvider("restart")
	process := startDiscoveryProcess(t, records, 0, provider, "alpha", "beta")
	process.want("before a restart", process.run("chat", special, first), special, first)

	process = startDiscoveryProcess(t, records, 0, provider, "alpha")
	process.want("one server isn't ready yet", process.run("chat", second), second, special)
	process.connect("beta")
	process.want("both are ready", process.run("chat"), second, special, first)
	process.ResetSession("chat")
	process.want("after an undo", process.run("chat"), second, special, first)
	process.want("another session", process.run("other"))

	process = startDiscoveryProcess(t, records, 0, provider, "alpha", "beta")
	process.want("tools of a server that was late", process.run("chat"), second, special, first)
	process = startDiscoveryProcess(t, records, 2, provider, "alpha", "beta")
	process.want("lower limit keeps the latest", process.run("chat"), second, special)
}

// The provider keeps natively discovered tools in the transcript.
func TestNativeDiscoveryIgnoresLoadedToolsRecord(t *testing.T) {
	t.Parallel()
	records := &testutil.SessionRecords{}
	process := startDiscoveryProcess(t, records, 0, mockprovider.NewMockProvider("portable"), "alpha")
	process.run("chat", "alpha__special_action")
	process = startDiscoveryProcess(t, records, 0, &nativeScriptProvider{supported: true}, "alpha")
	process.want("native request", process.run("chat"))
	if specs := process.ActiveToolSpecs("chat"); len(specs) != 0 {
		t.Fatalf("loaded %v without the model seeing them", toolNames(specs))
	}
}
