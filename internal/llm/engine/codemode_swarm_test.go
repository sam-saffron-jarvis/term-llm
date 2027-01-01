package engine

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const codeSwarmPlan = `{agents:[{agent:'developer',prompt:'inspect'}]}`

type codeSwarmNativeTool struct{ codeTestTool }

func (t codeSwarmNativeTool) ToolOrigin() core.ToolOrigin {
	return core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: t.name}
}

type codeSwarmSpawnTool struct {
	codeSwarmNativeTool
	runSwarm func(context.Context, json.RawMessage) (core.ToolOutput, error)
}

func (t codeSwarmSpawnTool) SwarmLimit(context.Context) int {
	if t.runSwarm == nil {
		return 0
	}
	return 17
}
func (t codeSwarmSpawnTool) SwarmBoardLimit() int { return t.SwarmLimit(context.Background()) }
func (t codeSwarmSpawnTool) CallSwarmBoard(_ context.Context, op string, args json.RawMessage) (json.RawMessage, error) {
	return json.Marshal(op + string(args))
}
func (t codeSwarmSpawnTool) RunSwarm(ctx context.Context, args json.RawMessage, _ func(func() error)) (core.ToolOutput, error) {
	return t.runSwarm(ctx, args)
}

type codeSwarmAuthority map[string]core.Tool

func (a codeSwarmAuthority) Tool(name string) (core.Tool, bool) {
	tool, ok := a[name]
	return tool, ok
}

func (codeSwarmAuthority) Close() {}

func codeSwarmInstall(t *testing.T, e *Engine, run func(context.Context, json.RawMessage) (core.ToolOutput, error)) (codeSwarmSpawnTool, codeSwarmNativeTool) {
	t.Helper()
	ordinary := func(_ context.Context, args json.RawMessage) (core.ToolOutput, error) {
		return core.TextOutput("ordinary:" + string(args)), nil
	}
	spawn := codeSwarmSpawnTool{codeSwarmNativeTool{codeTestTool{name: "spawn_agent", run: ordinary}}, run}
	wait := codeSwarmNativeTool{codeTestTool{name: "wait_agent", run: ordinary}}
	must.NoErr(t, e.RegisterTool(spawn))
	must.NoErr(t, e.RegisterTool(wait))
	return spawn, wait
}

func runCodeSwarmCell(t *testing.T, e *Engine, ctx context.Context, code, want string) core.CodeModeCallResult {
	t.Helper()
	result, err := e.ExecCodeMode(ctx, code, 0, 0)
	must.NoErr(t, err)
	result = awaitCodeModeTerminal(t, e, ctx, result)
	if result.Status != "completed" || result.IsError || partsText(result) != want {
		t.Fatalf("cell result = %+v (text %q), want completed with text %q", result, partsText(result), want)
	}
	return result
}

func TestCodeModeSwarmUsesBoundNativeAuthority(t *testing.T) {
	e := newFastSettleCodeEngine()
	var liveRuns atomic.Int32
	spawn, wait := codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) {
		liveRuns.Add(1)
		return core.ToolOutput{}, errors.New("used live spawn instead of captured authority")
	})
	spawn.runSwarm = func(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
		if core.SessionIDFromContext(ctx) != "swarm-parent" || !nestedExecution(ctx) || core.CallIDFromContext(ctx) == "" || core.CallIDFromContext(ctx) == "outer" {
			return core.ToolOutput{}, errors.New("missing nested parent identity")
		}
		if string(args) != `{"agents":[{"agent":"developer","prompt":"inspect"}]}` {
			return core.ToolOutput{}, errors.New("unexpected swarm arguments: " + string(args))
		}
		return core.ToolOutput{Content: "presentation only", Programmatic: json.RawMessage(`{"status":"partial"}`)}, nil
	}
	e.SetCodeModeAuthorityCapture(func(context.Context, core.CodeModeCellRef, []string) (core.CodeModeAuthority, error) {
		return codeSwarmAuthority{"spawn_agent": spawn, "wait_agent": wait}, nil
	})
	ctx := asyncCodeContext("swarm-parent", "outer")
	result := runCodeSwarmCell(t, e, ctx, `
		if (!swarm.help().includes('Host concurrency: 17')) throw Error('missing bound concurrency');
		const receipt = await swarm.run(`+codeSwarmPlan+`);
		const ordinary = await tools.spawn_agent(`+codeSwarmPlan+`);
		text(receipt.status + '|' + ordinary.text);
	`, `partial|ordinary:{"agents":[{"agent":"developer","prompt":"inspect"}]}`)
	if len(result.Calls) != 2 || result.Calls[0].Outcome != "completed" || result.Calls[1].Outcome != "completed" {
		t.Fatalf("expected two completed nested calls: %+v", result.Calls)
	}
	args := json.RawMessage(`{"agents":[{"agent":"developer","prompt":"inspect"}]}`)
	direct := e.executeSingleToolCallOutcomeSafe(ctx, core.ToolCall{ID: "direct", Name: "spawn_agent", Arguments: args}, corestream.Sender{}, false, false)
	if direct.err != nil || direct.output.Content != "ordinary:"+string(args) || liveRuns.Load() != 0 {
		t.Fatalf("direct spawn changed: %+v, live swarm runs: %d", direct, liveRuns.Load())
	}
}

func TestCodeModeSwarmRequiresBothAdmittedNativeTools(t *testing.T) {
	for _, name := range []string{"bound spawn disabled", "bound wait missing", "spawn filtered", "wait filtered", "client wait"} {
		t.Run(name, func(t *testing.T) {
			e := newFastSettleCodeEngine()
			spawn, wait := codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				return core.ToolOutput{}, errors.New("unexpected swarm launch")
			})
			ctx := asyncCodeContext("swarm-disabled", "outer")
			want := "undefined|spawn_agent,wait_agent"
			bound := codeSwarmAuthority{"spawn_agent": spawn, "wait_agent": wait}
			switch name {
			case "bound spawn disabled":
				spawn.runSwarm = nil
				bound["spawn_agent"] = spawn
			case "bound wait missing":
				delete(bound, "wait_agent")
			case "spawn filtered":
				e.SetAllowedToolsFilter([]string{codemode.ExecToolName, "wait_agent"})
				want = "undefined|wait_agent"
			case "wait filtered":
				e.SetAllowedToolsFilter([]string{codemode.ExecToolName, "spawn_agent"})
				want = "undefined|spawn_agent"
			case "client wait":
				e.UnregisterTool("wait_agent")
				ctx, _ = codeModeClientsFixture(t, "wait_agent")
				ctx = core.ContextWithSessionID(ctx, "session_original")
				bound = nil
			}
			if bound != nil {
				e.SetCodeModeAuthorityCapture(func(context.Context, core.CodeModeCellRef, []string) (core.CodeModeAuthority, error) {
					return bound, nil
				})
			}
			runCodeSwarmCell(t, e, ctx, `text(typeof swarm + '|' + Object.keys(tools).join(','));`, want)
		})
	}
}

func TestCodeModeSwarmRechecksRevocationBeforeDispatch(t *testing.T) {
	for _, revoked := range []string{"spawn_agent", "wait_agent"} {
		t.Run(revoked, func(t *testing.T) {
			e := newFastSettleCodeEngine()
			var calls atomic.Int32
			codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) {
				calls.Add(1)
				return core.ToolOutput{Programmatic: json.RawMessage(`{"status":"completed"}`)}, nil
			})
			started, release := make(chan struct{}, 1), make(chan struct{}, 1)
			defer close(release)
			must.NoErr(t, e.RegisterTool(codeModeBlockingTool(started, release)))
			ctx := asyncCodeContext("swarm-revoke", "outer")
			first, err := e.ExecCodeMode(ctx, `
				const run = swarm.run;
				await tools.hold({});
				try { await run(`+codeSwarmPlan+`); text('dispatched'); }
				catch (e) { text('rejected'); }
			`, 0, 0)
			must.NoErr(t, err)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatalf("cell never reached pause before dispatch: %+v", first)
			}
			e.UnregisterTool(revoked)
			// Signal the blocked tool without closing twice on a failing test.
			release <- struct{}{}
			result := awaitCodeModeTerminal(t, e, ctx, first)
			if result.Status != "completed" || partsText(result) != "rejected" || calls.Load() != 0 {
				t.Fatalf("revoked %s dispatched: %+v, swarm calls=%d", revoked, result, calls.Load())
			}
		})
	}
}

func TestCodeModeSwarmRejectsHostError(t *testing.T) {
	e := newFastSettleCodeEngine()
	codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) {
		return core.ToolOutput{}, errors.New("invalid roster")
	})
	result := runCodeSwarmCell(t, e, asyncCodeContext("swarm-errors", "outer"), `
		try { await swarm.run(`+codeSwarmPlan+`); text('resolved'); }
		catch (e) { text(e.code + '|' + e.message.includes('invalid roster')); }
	`, "tool_error|true")
	if len(result.Calls) != 1 || result.Calls[0].Status != "failed" {
		t.Fatalf("expected failed swarm call: %+v", result.Calls)
	}
}

func TestCodeModeSwarmHintIsTurnScoped(t *testing.T) {
	e := newFastSettleCodeEngine()
	codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) { panic("hint launched a swarm") })
	specs := []core.ToolSpec{{Name: swarmSpawnName, Description: "Spawn."}, {Name: codemode.LegacyToolName}}
	for _, name := range []string{codemode.ExecToolName, codemode.WaitToolName, codemode.CancelToolName} {
		tool := codeSwarmNativeTool{codeTestTool{name: name}}
		must.NoErr(t, e.RegisterTool(tool))
		specs = append(specs, tool.Spec())
	}
	req := core.Request{Tools: specs}
	e.addSwarmHint(t.Context(), &req)
	spawn, script := req.Tools[0].Description, req.Tools[2].Description
	if !strings.HasPrefix(spawn, "Spawn.") || !strings.Contains(spawn, "swarm.run() via spawn_script") ||
		!strings.Contains(script, "prefer swarm.run()") || !strings.Contains(script, "return swarm.help()") {
		t.Fatalf("missing swarm guidance: %+v", req.Tools)
	}
	if req.Tools[1].Description != "" || specs[0].Description != "Spawn." || specs[2].Description != "" {
		t.Fatalf("hint leaked: %+v, original %+v", req.Tools, specs)
	}
	for i := 2; i < len(specs); i++ {
		req.Tools = slices.Delete(slices.Clone(specs), i, i+1)
		e.addSwarmHint(t.Context(), &req)
		for _, spec := range req.Tools {
			if strings.Contains(spec.Description, "swarm") {
				t.Fatalf("%s advertised swarm without %s", spec.Name, specs[i].Name)
			}
		}
	}
	allowed := []string{codemode.ExecToolName, codemode.WaitToolName, codemode.CancelToolName, swarmSpawnName, swarmWaitName}
	for i, name := range allowed {
		e.SetAllowedToolsFilter(slices.Delete(slices.Clone(allowed), i, i+1))
		req.Tools = specs
		e.addSwarmHint(t.Context(), &req)
		if req.Tools[0].Description != "Spawn." || req.Tools[2].Description != "" {
			t.Fatalf("hint survived revocation of %s", name)
		}
	}
}

func TestCodeModeSwarmBoardCallsAreAuditedAndRevocable(t *testing.T) {
	e := newFastSettleCodeEngine()
	codeSwarmInstall(t, e, func(context.Context, json.RawMessage) (core.ToolOutput, error) {
		return core.ToolOutput{}, errors.New("board call launched a swarm")
	})
	result := runCodeSwarmCell(t, e, asyncCodeContext("swarm-board", "outer"), `text(await swarm.read('s1'));`, `read{"id":"s1"}`)
	if len(result.Calls) != 1 || result.Calls[0].Name != "swarm.read" || result.Calls[0].Outcome != "completed" {
		t.Fatalf("calls = %+v", result.Calls)
	}

	started, release := make(chan struct{}, 1), make(chan struct{})
	must.NoErr(t, e.RegisterTool(codeModeBlockingTool(started, release)))
	ctx := asyncCodeContext("swarm-board-revoked", "outer")
	first, err := e.ExecCodeMode(ctx, `await tools.hold({});
		try { await swarm.post('s1', {to: 'all', message: 'x'}); text('posted'); } catch (e) { text(e.code); }`, 0, 0)
	must.NoErr(t, err)
	<-started
	e.UnregisterTool("wait_agent")
	close(release)
	if result := awaitCodeModeTerminal(t, e, ctx, first); partsText(result) != "permission_denied" {
		t.Fatalf("revoked post = %+v", result)
	}
}
