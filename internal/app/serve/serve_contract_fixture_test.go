package serve

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func writeServeContractConfig(t *testing.T, content string) {
	t.Helper()
	home := t.TempDir()
	for key, subdir := range map[string]string{"HOME": "home", "XDG_CONFIG_HOME": "config", "XDG_DATA_HOME": "data", "XDG_CACHE_HOME": "cache"} {
		t.Setenv(key, filepath.Join(home, subdir))
	}
	t.Setenv("TERM_LLM_SERVE_TOKEN", "")
	t.Setenv("TERM_LLM_SERVE_PUBLIC_URL", "")
	dir := filepath.Join(home, "config", "term-llm")
	must.NoErr(t, os.MkdirAll(dir, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(content), 0o600))
}
