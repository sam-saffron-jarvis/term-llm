package usage

import (
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestClaudeLogsPriceOneHourCacheWrites(t *testing.T) {
	dir := t.TempDir()
	project := filepath.Join(dir, claudeProjectsDirName, "project")
	must.NoErr(t, os.MkdirAll(project, 0o755))
	// The second line has no breakdown, as in logs from older versions.
	log := `{"timestamp":"2026-12-01T00:00:00Z","requestId":"r1","message":{"id":"m1","model":"claude-opus-5","usage":{"input_tokens":1000000,"output_tokens":0,"cache_creation_input_tokens":1000000,"cache_creation":{"ephemeral_5m_input_tokens":600000,"ephemeral_1h_input_tokens":400000}}}}
{"timestamp":"2026-12-01T00:00:01Z","requestId":"r2","message":{"id":"m2","model":"claude-opus-5","usage":{"input_tokens":1000000,"output_tokens":0,"cache_creation_input_tokens":1000000}}}
`
	must.NoErr(t, os.WriteFile(filepath.Join(project, "session.jsonl"), []byte(log), 0o600))
	t.Setenv(claudeConfigDirEnv, dir)
	result := LoadClaudeUsage()
	if len(result.Errors) != 0 || len(result.Entries) != 2 {
		t.Fatalf("result = %+v", result)
	}
	fetcher := NewPricingFetcher()
	fetcher.cacheDir = t.TempDir()
	fetcher.httpClient = nil
	// Input is $5 throughout; writes are $6.25 for five minutes, $10 for an hour.
	for i, want := range []float64{5 + 0.6*6.25 + 0.4*10, 5 + 6.25} {
		cost, err := fetcher.CalculateCostLocal(result.Entries[i])
		must.NoErr(t, err)
		if math.Abs(cost-want) > 1e-9 {
			t.Errorf("entry %d cost %g, want %g", i, cost, want)
		}
	}
}
