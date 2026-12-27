package serve

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestSpawnRunnerHostToolsAreCallableAndRunScoped(t *testing.T) {
	const (
		name   = "swarm_probe"
		callID = "host-probe-call"
		output = "from host tool"
	)
	for _, tc := range []struct{ name, enabled string }{
		{"without agent tools", ""},
		{"with agent tools", tools.ReadFileToolName},
		{"fixed roster", tools.ReadFileToolName + ", spawn_agent"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, observer := newChildAskUserToolFixture(t, tc.enabled, "")
			tool := testutil.NewMockTool(name, output)
			injected := mockprovider.NewMockProvider("debug").
				AddToolCall(callID, name, map[string]any{}).
				AddTextResponse("first child finished")
			plain := mockprovider.NewMockProvider("debug").AddTextResponse("second child finished")
			observer.providers = map[string]*mockprovider.MockProvider{"injected": injected, "plain": plain}
			runner := f.env.runtime.spawnRunner
			runner.SetChildRunObserver(observer)
			req := runpkg.ChildRunRequest{
				Kind: runpkg.ChildRunSpawnAgent, AgentName: "drill-child", Depth: 1,
				BaseDir: t.TempDir(), ParentSessionID: f.parent.ID, SkipOnComplete: true,
				DisableDelegation: tc.name == "fixed roster",
				RunID:             "injected", Prompt: "injected", HostTools: []core.Tool{tool},
			}
			must.NoErr(t, must.ErrOf(runner.RunChild(t.Context(), req, nil)))
			requests := injected.RecordedRequests()
			if len(requests) < 2 {
				t.Fatalf("provider received %d requests, want a tool call and follow-up", len(requests))
			}
			specs := requests[0].Tools
			if req.DisableDelegation && countSwarmToolSpecs(specs, tools.SpawnAgentToolName) > 0 {
				t.Error("fixed roster advertised spawn_agent")
			}
			if got := countSwarmToolSpecs(specs, name); got != 1 {
				t.Errorf("host tool listed %d times in provider request, want 1", got)
			}
			if got := countSwarmToolSpecs(specs, tools.ReadFileToolName) > 0; got != (tc.enabled != "") {
				t.Errorf("agent read_file present = %v for enabled tools %q", got, tc.enabled)
			}
			if !slices.ContainsFunc(requests[1].Messages, func(msg core.Message) bool {
				return slices.ContainsFunc(msg.Parts, func(part core.Part) bool {
					r := part.ToolResult
					return r != nil && r.ID == callID && !r.IsError && core.ToolResultTextContent(r) == output
				})
			}) {
				t.Error("provider follow-up did not receive the host tool's result")
			}

			req.RunID, req.Prompt, req.HostTools = "plain", "plain", nil
			must.NoErr(t, must.ErrOf(runner.RunChild(t.Context(), req, nil)))
			requests = plain.RecordedRequests()
			if len(requests) == 0 {
				t.Fatal("second child did not call its provider")
			}
			if got := countSwarmToolSpecs(requests[0].Tools, name); got != 0 {
				t.Errorf("host tool listed %d times in uninjected child, want 0", got)
			}
		})
	}
}

func countSwarmToolSpecs(specs []core.ToolSpec, name string) int {
	count := 0
	for _, spec := range specs {
		if spec.Name == name {
			count++
		}
	}
	return count
}
