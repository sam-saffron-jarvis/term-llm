package tools

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	"github.com/term-llm/term-llm/internal/codemode"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/swarm"
)

func (c SpawnConfig) swarmLimit() int {
	if c.MaxSwarmParallel <= 0 {
		return min(c.MaxParallel, swarm.MaxMembers)
	}
	return min(c.MaxSwarmParallel, swarm.MaxMembers)
}

// SwarmLimit reports the host concurrency ceiling, or zero if unavailable.
func (t *SpawnAgentTool) SwarmLimit(ctx context.Context) int {
	if agentLifecycleRestricted(ctx) || t.swarmAvailability() != nil {
		return 0
	}
	return t.config.swarmLimit()
}

// SwarmBoardLimit is SwarmLimit without the turn restriction, which stops new
// work but not reading the boards of swarms already launched.
func (t *SpawnAgentTool) SwarmBoardLimit() int {
	if t.swarmAvailability() != nil {
		return 0
	}
	return t.config.swarmLimit()
}

// CallSwarmBoard lists, reads or posts to boards launched by the calling session.
func (t *SpawnAgentTool) CallSwarmBoard(ctx context.Context, op string, args json.RawMessage) (json.RawMessage, error) {
	if err := t.swarmAvailability(); err != nil {
		return nil, err
	}
	if op == "post" && agentLifecycleRestricted(ctx) {
		return nil, &codemode.Error{Code: "permission_denied", Message: "this host lifecycle turn cannot steer child work"}
	}
	parent := resolveAgentParent(ctx, t.snapshotLocalSpawnPolicy().runner)
	raw, err := t.SwarmBoards().ParentCall(parent, op, args)
	if err != nil {
		return nil, &codemode.Error{Code: "invalid_swarm", Message: err.Error()}
	}
	return raw, nil
}

// SwarmBoards returns the read-only activity history shared by this tool's cell bindings.
func (t *SpawnAgentTool) SwarmBoards() *swarm.BoardHistory {
	if t == nil || t.manager == nil {
		return nil
	}
	return &t.manager.swarmBoards
}

func (t *SpawnAgentTool) swarmAvailability() error {
	if t == nil || t.manager == nil {
		return errors.New("swarm requires a configured spawn_agent manager")
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.remainingDepth < 1 {
		return errors.New("spawn depth budget exhausted (this agent may spawn 0 more levels)")
	}
	if _, ok := t.runner.(SpawnAgentRunnerWithOptions); !ok {
		return errors.New("spawn_agent runner does not support swarm member options")
	}
	if _, ok := t.runner.(swarmAgentChecker); !ok {
		return errors.New("spawn_agent runner does not support swarm preflight")
	}
	return nil
}

// RunSwarm validates the complete plan before launching any native children.
func (t *SpawnAgentTool) RunSwarm(ctx context.Context, raw json.RawMessage, stage func(func() error)) (core.ToolOutput, error) {
	if agentLifecycleRestricted(ctx) {
		return core.ToolOutput{}, errors.New("this host lifecycle turn cannot spawn child work")
	}
	if err := t.swarmAvailability(); err != nil {
		return core.ToolOutput{}, err
	}
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	plan, opts, err := swarm.ParseCodeMode(ctx, raw)
	if err != nil {
		return core.ToolOutput{}, &codemode.Error{Code: "invalid_swarm", Message: err.Error(), Outcome: "not_dispatched"}
	}
	if err := t.prepareSwarm(ctx, &plan, opts); err != nil {
		return core.ToolOutput{}, &codemode.Error{Code: "invalid_swarm", Message: err.Error(), Outcome: "not_dispatched"}
	}

	// A caught swarm rejection can still leave the enclosing cell successful.
	// Forward collection callbacks only when the receipt is ready to deliver.
	var mu sync.Mutex
	var commits []func() error
	stageResult := stage
	if stage != nil {
		stageResult = func(commit func() error) {
			mu.Lock()
			commits = append(commits, commit)
			mu.Unlock()
		}
	}
	board := swarm.NewBoard()
	parent := resolveAgentParent(ctx, t.snapshotLocalSpawnPolicy().runner)
	finish := t.SwarmBoards().Start(parent, opts.Label, plan, board)
	defer finish()
	receipt, err := swarm.ExecuteCodeMode(ctx, plan, opts.Concurrency, board, t.swarmWorker(opts, stageResult))
	if err != nil {
		return core.ToolOutput{}, err
	}
	for _, commit := range commits {
		stage(commit)
	}
	return core.ToolOutput{Programmatic: receipt}, nil
}
