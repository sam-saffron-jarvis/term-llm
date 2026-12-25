package serve

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/mcpstart"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestExecRunnerPicksUpMCPOverlay(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{})

	exe, err := os.Executable()
	must.NoErr(t, err, "os.Executable")
	overlayPath := filepath.Join(t.TempDir(), "ci-mcp.json")
	payload, err := json.Marshal(map[string]any{
		"mcpServers": map[string]mcp.ServerConfig{
			"ci": {
				Command: exe,
				Env:     map[string]string{mcptest.ChildEnv: "1"},
			},
		},
	})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(overlayPath, payload, 0o600))

	overlay, err := mcp.ParseConfigOverlay([]string{overlayPath}, true)
	must.NoErr(t, err)

	cfg := &config.Config{
		DefaultProvider: "mock",
		Providers: map[string]config.ProviderConfig{
			"mock": {Model: "mock-model"},
		},
	}
	provider := mockprovider.NewMockProvider("mock").
		AddToolCall("call-1", "ci__greet", map[string]any{"name": "exec"}).
		AddTextResponse("done")

	var stderr bytes.Buffer
	runner := NewRunner(cfg, RunnerOptions{
		ConfigSet:     true,
		LoadMCPConfig: mcpstart.OverlayLoader(overlay, nil),
		MCPOverlay:    overlay,
		ErrWriter:     &stderr,
	})

	env, err := runner.Prepare(context.Background(), runpkg.Request{
		Platform:         runpkg.PlatformExec,
		DeferSession:     true,
		ProviderInstance: provider,
	}, nil)
	if err != nil {
		t.Fatalf("runner.Prepare failed: %v\nstderr:\n%s", err, stderr.String())
	}
	defer env.Close()

	llmReq := env.Request()
	if !llmReq.EnableToolDiscovery {
		t.Fatal("expected EnableToolDiscovery=true for overlay-only exec run")
	}
	must.NoErr(t, must.ErrOf(env.RunWithEvents(context.Background(), false, false, []core.Message{core.UserText("hi")}, llmReq, nil)), "RunWithEvents failed")

	reqs := provider.RecordedRequests()
	if len(reqs) != 2 {
		t.Fatalf("recorded requests = %d, want 2", len(reqs))
	}
	foundTool := false
	for _, spec := range reqs[0].Tools {
		if spec.Name == "ci__greet" {
			foundTool = true
			break
		}
	}
	if !foundTool {
		t.Fatalf("exec runner did not expose overlay tool ci__greet: %+v", reqs[0].Tools)
	}
	foundResult := false
	for _, msg := range reqs[1].Messages {
		for _, part := range msg.Parts {
			if part.ToolResult != nil && strings.Contains(part.ToolResult.Content, "hi exec") {
				foundResult = true
			}
		}
	}
	if !foundResult {
		t.Fatalf("exec runner did not execute overlay tool ci__greet: %+v", reqs[1].Messages)
	}
	if env.runtime.mcpSetting != "" {
		t.Fatalf("durable mcpSetting = %q, want empty", env.runtime.mcpSetting)
	}
}
