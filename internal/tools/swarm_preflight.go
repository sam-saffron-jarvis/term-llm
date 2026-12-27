package tools

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/tools/spawnmodel"
)

type swarmAgentChecker interface {
	CheckSwarmAgent(ctx context.Context, name, model string, toolNames []string) error
}

// prepareSwarm checks the entire roster before any member can be started.
// MaxTurns is a ceiling applied to each member's normal grant at launch.
func (t *SpawnAgentTool) prepareSwarm(ctx context.Context, plan *swarm.Plan, opts swarm.CodeOptions) error {
	if err := formatutil.ValidDisplayLabel(opts.Label); err != nil {
		return err
	}
	policy := t.snapshotLocalSpawnPolicy()
	checker, ok := policy.runner.(swarmAgentChecker)
	if !ok {
		return errors.New("spawn_agent runner does not support swarm preflight")
	}
	toolNames := make([]string, len(plan.Tools))
	for i, tool := range plan.Tools {
		toolNames[i] = tool.Name
	}

	type selection struct{ agent, model string }
	resolved := make(map[selection]string)
	for _, member := range plan.Members {
		if err := ctx.Err(); err != nil {
			return err
		}
		key := selection{member.Agent, member.Model}
		if _, ok := resolved[key]; ok {
			continue
		}
		if err := policy.authorize(member.Agent, false); err != nil {
			return fmt.Errorf("swarm preflight %s (%s): %w", member.ID, member.Agent, err)
		}
		model, err := spawnmodel.Resolve(ctx, policy.runner, member.Model)
		if err != nil {
			return fmt.Errorf("swarm preflight %s (%s): %w", member.ID, member.Agent, err)
		}
		if err := checker.CheckSwarmAgent(ctx, member.Agent, cmp.Or(model, strings.TrimSpace(t.config.AgentModels[member.Agent])), toolNames); err != nil {
			return fmt.Errorf("swarm preflight %s (%s): %w", member.ID, member.Agent, err)
		}
		resolved[key] = model
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	for i := range plan.Members {
		member := &plan.Members[i]
		member.Model = resolved[selection{member.Agent, member.Model}]
	}
	return nil
}
