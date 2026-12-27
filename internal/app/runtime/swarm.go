package runtime

import (
	"context"
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
)

// CheckSwarmMember checks a concrete worker selection offline, under the
// caller's model policy. The actual child still goes through normal admission.
func CheckSwarmMember(ctx context.Context, base *config.Config, name string, hostNames []string, in ModelSelectionInput) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	agent, err := LoadAgent(name, base)
	if err != nil {
		return err
	}

	cfg := CloneConfig(base)
	if cfg.Providers == nil {
		cfg.Providers = make(map[string]config.ProviderConfig)
	}

	modelOverride := strings.TrimSpace(in.ModelOverride)
	// Dynamic tools (e.g. MCP) are checked again on the member's actual engine.
	for _, tool := range hostNames {
		if RunnerReservedToolName(agent, tool) {
			return fmt.Errorf("swarm tool %q conflicts with a reserved or configured tool name", tool)
		}
	}
	in.Agent, in.ModelOverride, in.CachedCatalogOnly = agent, modelOverride, true
	selected, _, err := SelectRunModel(ctx, cfg, in)
	if err != nil {
		return err
	}
	if _, _, err := llm.ParseProviderModel(selected.Provider, base); err != nil {
		return err
	}
	return llm.ProviderUnavailableError(cfg, selected.Provider)
}
