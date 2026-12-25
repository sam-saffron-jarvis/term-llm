package llm

import (
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewProviderPreservesDebugVariantOverride(t *testing.T) {
	cfg := &config.Config{
		DefaultProvider: "debug",
		Providers: map[string]config.ProviderConfig{
			"debug": {Model: "compaction"},
		},
	}
	provider, err := NewProvider(cfg)
	must.NoErr(t, err, "NewProvider() error")
	if got := provider.Name(); got != "debug:compaction" {
		t.Fatalf("provider name = %q, want debug:compaction", got)
	}
}

func TestDebugCompactionModelLimits(t *testing.T) {
	if got := InputLimitForProviderModel("debug", "compaction"); got != 19_000 {
		t.Fatalf("input limit = %d, want 19000", got)
	}
	if got := OutputLimitForModel("compaction"); got != 1_000 {
		t.Fatalf("output limit = %d, want 1000", got)
	}
}
