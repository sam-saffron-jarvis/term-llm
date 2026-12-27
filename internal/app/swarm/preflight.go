package swarm

import (
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/swarm"
)

func preflight(ctx context.Context, cfg *config.Config, plan swarm.Plan) error {
	type selection struct{ agent, model string }
	names := make([]string, len(plan.Tools))
	for i, tool := range plan.Tools {
		names[i] = tool.Name
	}
	checked := make(map[selection]struct{})
	for _, member := range plan.Members {
		key := selection{agent: member.Agent, model: member.Model}
		if _, ok := checked[key]; ok {
			continue
		}
		if err := checkOverride(cfg, key.model); err != nil {
			return fmt.Errorf("preflight %s (@%s): %w", member.ID, member.Agent, err)
		}
		if err := runtime.CheckSwarmMember(ctx, cfg, key.agent, names, runtime.ModelSelectionInput{ModelOverride: key.model}); err != nil {
			return fmt.Errorf("preflight %s (@%s): %w", member.ID, member.Agent, err)
		}
		checked[key] = struct{}{}
	}
	return ctx.Err()
}

func checkOverride(base *config.Config, modelOverride string) error {
	if modelOverride != "" {
		// Swarm's explicit selections are provider:model. Validate before the
		// runtime can interpret an unknown provider prefix as a local model tag.
		_, model, err := llm.ParseProviderModel(modelOverride, base)
		if err != nil {
			return fmt.Errorf("model override %q: %w", modelOverride, err)
		}
		if !strings.Contains(modelOverride, ":") || model == "" {
			return fmt.Errorf("model override %q must be provider:model", modelOverride)
		}
	}

	return nil
}
