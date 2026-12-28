package swarm

import (
	"context"
	"errors"

	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/tools"
)

func newRunner(cfg *config.Config) (*appserve.SpawnAgentRunner, error) {
	if cfg == nil {
		return nil, errors.New("swarm requires a configuration")
	}
	// Inherit prompt policy, but leave callbacks unset so workers cannot ask
	// for approvals. Existing agent tool permissions still apply.
	approval := tools.NewApprovalManager(nil)
	approval.SetApprovalMode(tools.ModePrompt)
	return appserve.NewSpawnAgentRunnerWithStore(cfg, false, approval, nil, "")
}

func runnerWorker(r *appserve.SpawnAgentRunner, opts swarm.Options) swarm.Worker {
	return func(ctx context.Context, m swarm.Member, suffix string, hostTools []core.Tool) swarm.Result {
		remainingDepth := 0 // nil would let the agent use its usual spawn budget.
		child, err := r.RunChild(ctx, run.ChildRunRequest{
			Kind:              run.ChildRunSpawnAgent,
			RunID:             m.ID,
			AgentName:         m.Agent,
			Prompt:            m.Prompt,
			ModelOverride:     m.Model,
			Depth:             1,
			RemainingDepth:    &remainingDepth,
			SkipOnComplete:    true,
			MaxTurnsOverride:  opts.MaxTurns,
			SystemSuffix:      suffix,
			HostTools:         hostTools,
			OnEngineReady:     m.Inbox.Attach,
			DisableDelegation: true,
			ReadDirs:          opts.ReadDirs,
			WriteDirs:         opts.WriteDirs,
		}, nil)
		result := swarm.Result{ID: m.ID, Agent: m.Agent, Model: child.Model, Provider: child.Provider, Output: child.Output}
		if err != nil {
			result.Error = err.Error()
		}
		return result
	}
}
