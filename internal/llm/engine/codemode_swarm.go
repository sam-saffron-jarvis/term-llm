package engine

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
)

const (
	swarmSpawnName = "spawn_agent"
	swarmWaitName  = "wait_agent"

	swarmNotAdmitted = "swarm requires admitted native spawn_agent and wait_agent"
)

type nativeSwarmTool interface {
	core.Tool
	// SwarmLimit is zero when this turn cannot launch a swarm.
	SwarmLimit(context.Context) int
	// SwarmBoardLimit is the same ceiling, but ignores turn restrictions that
	// stop launches and not board reads.
	SwarmBoardLimit() int
	CallSwarmBoard(ctx context.Context, op string, args json.RawMessage) (json.RawMessage, error)
	RunSwarm(context.Context, json.RawMessage, func(func() error)) (core.ToolOutput, error)
}

func (c *nestedCell) SwarmLimit(context.Context) int {
	if tool := c.swarmSpawn(); tool != nil {
		return tool.SwarmBoardLimit()
	}
	return 0
}

func (c *nestedCell) CallSwarm(ctx context.Context, op string, args json.RawMessage) (json.RawMessage, error) {
	if op == "run" {
		return c.call(ctx, swarmSpawnName, args, true)
	}
	return c.callSwarmBoard(ctx, op, args)
}

// callSwarmBoard runs an immediate in-memory operation. It takes no tool permit,
// so it still works while swarm.run occupies them, and it is audited under its
// own name rather than as another spawn.
func (c *nestedCell) callSwarmBoard(ctx context.Context, op string, args json.RawMessage) (json.RawMessage, error) {
	call := core.ToolCall{ID: core.NewSyntheticToolCallID(), Name: "swarm." + op, Arguments: args}
	if err := ctx.Err(); err != nil {
		return nil, c.failure(call, "cancelled", "not_dispatched", err.Error())
	}
	if len(args) > codemode.Limits.Arguments {
		return nil, c.failure(call, "arguments_limit", "not_dispatched", "oversized arguments")
	}
	tool := c.swarmSpawn()
	if tool == nil {
		return nil, c.failure(call, "permission_denied", "not_dispatched", swarmNotAdmitted)
	}
	for _, name := range []string{swarmSpawnName, swarmWaitName} {
		if _, err := c.identity(ctx, name); err != nil {
			return nil, c.failure(call, errorCode(err), "not_dispatched", err.Error())
		}
	}
	raw, err := tool.CallSwarmBoard(ctx, op, args)
	if err != nil {
		return nil, c.failure(call, errorCode(err), "not_dispatched", err.Error())
	}
	audit := core.CodeModeCallOutcome{ID: call.ID, Name: call.Name, Status: "completed", Outcome: "completed"}
	if len(args) <= 4096 {
		audit.Arguments = append(json.RawMessage(nil), args...)
	} else {
		audit.ArgumentsOmitted = true
	}
	c.record(audit)
	return raw, nil
}

func (c *nestedCell) swarmSpawn() nativeSwarmTool {
	if !c.background || c.swarmBinding(swarmWaitName) == nil {
		return nil
	}
	tool, _ := c.swarmBinding(swarmSpawnName).(nativeSwarmTool)
	return tool
}

// The name and the live allowlist alone are not enough: clients and remote
// tools cannot supply the native child service or its recovery binding.
func (c *nestedCell) swarmBinding(name string) core.Tool {
	origin := core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: name}
	tool := c.serverTools[name]
	if core.ToolOriginOf(tool) != origin {
		return nil
	}
	if c.authority != nil {
		bound, ok := c.authority.Tool(name)
		if !ok || core.ToolOriginOf(bound) != origin {
			return nil
		}
		tool = bound
	}
	return tool
}

func (c *nestedCell) swarmOverride(ctx context.Context) (core.Tool, error) {
	tool := c.swarmSpawn()
	if tool == nil {
		return nil, &codemode.Error{Code: "permission_denied", Message: swarmNotAdmitted}
	}
	if tool.SwarmLimit(ctx) <= 0 {
		return nil, &codemode.Error{Code: "permission_denied", Message: "swarm.run is not available on this turn"}
	}
	if _, err := c.identity(ctx, swarmWaitName); err != nil {
		return nil, err
	}
	return nestedSwarmTool{Tool: tool, swarm: tool, cell: c}, nil
}

type nestedSwarmTool struct {
	core.Tool
	swarm nativeSwarmTool
	cell  *nestedCell
}

func (t nestedSwarmTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	// A wait binding revoked while scheduling the native invocation can no
	// longer recover any result the receipt marks pending.
	if _, err := t.cell.identity(ctx, swarmWaitName); err != nil {
		return core.ToolOutput{}, &codemode.Error{Code: errorCode(err), Message: err.Error(), Outcome: "not_dispatched"}
	}
	return t.swarm.RunSwarm(ctx, args, t.cell.stageSwarm)
}

func projectSwarmResult(output core.ToolOutput) (json.RawMessage, error) {
	raw := output.Programmatic
	if output.ProgrammaticOversized || len(raw) > codemode.Limits.RawResult || !json.Valid(raw) {
		return nil, fmt.Errorf("invalid or oversized swarm receipt")
	}
	return raw, nil
}
