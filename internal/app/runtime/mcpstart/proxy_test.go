package mcpstart

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCatalogueLocalServerSurvivesDiscoveryFailure(t *testing.T) {
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{"local": {Command: "never-start"}})
	var requests atomic.Int32
	bridge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bridge.Close()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "config.yaml")
	const token = "test-bridge-secret-not-for-output"
	must.NoErr(t, os.WriteFile(path, []byte("proxy:\n  url: "+bridge.URL+"\n  token: "+token+"\n"), 0600))
	var warnings bytes.Buffer
	local, err := LoadCatalogue("local", &warnings)
	if err != nil || local.Servers["local"].Command != "never-start" || requests.Load() != 0 {
		t.Fatalf("local lookup should not require discovery: %v", err)
	}
	all, err := LoadCatalogue("", &warnings)
	if err != nil || len(all.Servers) != 1 || requests.Load() == 0 || !strings.Contains(warnings.String(), "local MCP servers only") || strings.Contains(warnings.String(), token) {
		t.Fatal("failed discovery should warn without leaking credentials and retain local entries")
	}
	must.NoErr(t, must.ErrOf(LoadCatalogue("", nil)))
	if _, err := LoadCatalogue("remote", &warnings); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("remote lookup should surface the discovery error: %v", err)
	}
}
