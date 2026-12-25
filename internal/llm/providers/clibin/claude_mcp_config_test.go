package clibin

import (
	"encoding/json"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"os"
	"testing"
)

func TestClaudeGeneratedMCPConfigAllowsLongRunningTools(t *testing.T) {
	provider := newClaudeBridgeTestProvider(t)
	endpoint := prepareTestBridge(t, provider, core.Request{Tools: []core.ToolSpec{testMCPTool("spawn_agent")}})
	data, err := os.ReadFile(endpoint.configPath)
	must.NoErr(t, err)
	var config struct {
		Servers map[string]struct {
			Timeout int `json:"timeout"`
		} `json:"mcpServers"`
	}
	must.NoErr(t, json.Unmarshal(data, &config))
	if got := config.Servers["term-llm"].Timeout; got != claudeMCPToolTimeoutMillis {
		t.Fatalf("timeout = %d, want %d", got, claudeMCPToolTimeoutMillis)
	}
}
