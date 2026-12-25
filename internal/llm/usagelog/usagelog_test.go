package usagelog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/usage"
)

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "usagelog")
	if err != nil {
		panic(err)
	}
	os.Setenv("XDG_DATA_HOME", dir) // before the shared logger picks its directory
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// A warming request that read everything from the cache has neither uncached
// input nor output, and still costs something.
func TestFullyCachedWarmingIsLoggedAndLoaded(t *testing.T) {
	Record("anthropic", "claude-opus-5-6", CacheKeepalive, core.Usage{CachedInputTokens: 6000})
	files, err := filepath.Glob(filepath.Join(os.Getenv("XDG_DATA_HOME"), "term-llm", "usage", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("log files = %v, %v", files, err)
	}
	line, err := os.ReadFile(files[0])
	must.NoErr(t, err)
	if !strings.Contains(string(line), `"purpose":"cache_keepalive"`) {
		t.Errorf("log entry = %s", line)
	}
	result := usage.LoadTermLLMUsage()
	if len(result.Entries) != 1 || result.Entries[0].CacheReadTokens != 6000 {
		t.Errorf("loaded %+v, %v", result.Entries, result.Errors)
	}
}
