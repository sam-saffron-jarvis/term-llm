package swarm

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunDebugWorkerJSONL(t *testing.T) {
	cfg, _ := swarmRunTestConfig(t)
	var out, diagnostics bytes.Buffer
	// The local debug provider only issues this scripted call when board_post
	// is advertised in the actual model request.
	err := Run(t.Context(), Options{
		Agent: "swarm-test-worker", Model: "debug:fast",
		Prompt: "call board_post message=ready", JSON: true, MaxTurns: 3,
	}, cfg, &out, &diagnostics)
	if err != nil {
		t.Fatalf("Run: %v; stdout=%s; diagnostics=%s", err, &out, &diagnostics)
	}
	line, rest, ok := bytes.Cut(out.Bytes(), []byte{'\n'})
	if !ok || len(rest) != 0 {
		t.Fatalf("expected one JSON line, got %q", out.Bytes())
	}
	var got swarm.Result
	must.NoErr(t, json.Unmarshal(line, &got))
	want := swarm.Result{
		ID: "w01", Agent: "swarm-test-worker", Model: "fast", Provider: "debug",
		Output: "Debug: Tool execution completed successfully.",
	}
	if got != want {
		t.Fatalf("result = %+v, want %+v", got, want)
	}
}

func TestRunPreflightsEveryAgentBeforeDispatch(t *testing.T) {
	cfg, dir := swarmRunTestConfig(t)
	manifest := filepath.Join(dir, "swarm.js")
	must.NoErr(t, os.WriteFile(manifest, []byte(`export default {
  agents: [
    {agent: 'swarm-test-worker', prompt: 'markdown*24,'},
    {agent: 'swarm-test-missing', prompt: 'markdown*24,'},
  ],
  tools: [],
};`), 0o600))

	var out bytes.Buffer
	err := Run(t.Context(), Options{File: manifest, Model: "debug:fast", JSON: true, Concurrency: 1}, cfg, &out, io.Discard)
	if !errors.Is(err, agents.ErrNotFound) || !strings.Contains(err.Error(), "swarm-test-missing") {
		t.Fatalf("Run error = %v, want error naming the missing agent", err)
	}
	if out.Len() != 0 {
		t.Fatalf("invalid plan emitted results: %q", out.Bytes())
	}
}

func swarmRunTestConfig(t *testing.T) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	t.Setenv("XDG_DATA_HOME", dir)

	agentDir := filepath.Join(dir, "agents", "swarm-test-worker")
	must.NoErr(t, os.MkdirAll(agentDir, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(agentDir, "agent.yaml"), []byte(`name: swarm-test-worker
skills: none
workspace: none
agents_md: "false"
tools:
  enabled: [read_file]
`), 0o600))
	return &config.Config{
		DefaultProvider: "debug",
		Providers:       map[string]config.ProviderConfig{"debug": {Model: "normal"}},
		Agents:          config.AgentsConfig{SearchPaths: []string{filepath.Dir(agentDir)}},
	}, dir
}

func TestSwarmRejectsInvalidOverridesBeforeDispatch(t *testing.T) {
	cfg, dir := swarmRunTestConfig(t)
	for _, tc := range []struct{ name, model, tools, want string }{
		{"unknown provider", "unknown-test-xyz:fast", "[]", "unknown-test-xyz"},
		{"no model", "debug", "[]", "provider:model"},
		{"shadowed built-in", "debug:fast", `[{name:"read_file",description:"Conflict",parameters:{type:"object"},execute(){return 1}}]`, "read_file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := filepath.Join(dir, "invalid.js")
			src := `export default {agents:[{agent:"swarm-test-worker",prompt:"first"},{agent:"swarm-test-worker",prompt:"second",model:"` + tc.model + `"}],tools:` + tc.tools + `}`
			must.NoErr(t, os.WriteFile(file, []byte(src), 0600))
			var out bytes.Buffer
			err := Run(t.Context(), Options{File: file}, cfg, &out, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tc.want) || out.Len() != 0 {
				t.Fatalf("err=%v output=%s, want %q before dispatch", err, out.String(), tc.want)
			}
		})
	}
}
