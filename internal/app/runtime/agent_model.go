package runtime

import (
	appagent "github.com/term-llm/term-llm/internal/app/agent"
	"github.com/term-llm/term-llm/internal/config"
)

// SpawnModelCatalog validates spawn_agent model overrides.
type SpawnModelCatalog = appagent.SpawnModelCatalog

// NewSpawnModelCatalog returns a spawn model catalog over cfg.
func NewSpawnModelCatalog(cfg *config.Config) SpawnModelCatalog {
	return appagent.NewSpawnModelCatalog(cfg)
}
