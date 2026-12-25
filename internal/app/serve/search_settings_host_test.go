package serve

import (
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResolveSettingsNoSearchDisablesAgentSearch(t *testing.T) {
	settings, err := ResolveSettings(&config.Config{}, &agents.Agent{Search: true}, CLIFlags{NoSearch: true}, "", "", "", 0, 20)
	must.NoErr(t, err, "ResolveSettings() error")
	if settings.Search {
		t.Fatal("Search = true, want false when --no-search overrides agent search")
	}
}
