package serve

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestServeRuntimeBindsScratchOnlyForRetainedNonAgySessions(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	t.Setenv(scratch.EnvVar, "/tmp/inherited-should-strip")
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	defer store.Close()

	workDir := t.TempDir()
	cfg := &config.Config{
		Tools: config.ToolsConfig{
			MaxToolOutputChars: config.DefaultToolsMaxToolOutputChars,
		},
	}

	buildRuntime := func(t *testing.T, sessID string, provider core.Provider) *serveRuntime {
		t.Helper()
		runner := newCmdRunner(cfg, cmdRunnerOptions{
			Store:        store,
			Tools:        "shell,read_file",
			ToolsSet:     true,
			ShellAllow:   []string{"*"},
			ApprovalMode: tools.ModeYolo,
			Yolo:         true,
		}).(*cmdRunner)
		env, err := runner.prepare(ctx, runpkg.Request{
			Platform:         runpkg.PlatformWeb,
			SessionID:        sessID,
			Cwd:              workDir,
			DeferSession:     true,
			ProviderInstance: provider,
		}, nil)
		must.NoErr(t, err)
		t.Cleanup(env.runtime.Close)
		return env.runtime
	}

	// 1. Retained stateful run gets scratch env + automatic spill receipt.
	retainedSess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", Mode: session.ModeChat}
	must.NoErr(t, store.Create(ctx, retainedSess))
	pRetained := mockprovider.NewMockProvider("mock")
	pRetained.AddToolCall("c1", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'R'",
	}).AddTextResponse("done")

	rtRetained := buildRuntime(t, retainedSess.ID, pRetained)
	var toolOut string
	_, err = rtRetained.RunWithEvents(ctx, true, false, []core.Message{core.UserText("go")}, core.Request{
		SessionID: retainedSess.ID,
		Model:     "mock",
		Tools:     rtRetained.engine.Tools().AllSpecs(),
	}, func(ev core.Event) error {
		if ev.Type == core.EventToolExecEnd && ev.ToolCallID == "c1" {
			toolOut = ev.ToolOutput
		}
		return nil
	})
	must.NoErr(t, err)
	if !strings.Contains(toolOut, "[Saved: spill://1.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]") {
		t.Fatalf("retained serve run missing spill receipt: %q", toolOut[max(0, len(toolOut)-140):])
	}

	// 2. Non-retained stateless run (stateful=false) gets NO scratch env and NO spill.
	pStateless := mockprovider.NewMockProvider("mock")
	pStateless.AddToolCall("c2", tools.ShellToolName, map[string]any{
		"command": `printf 'env=%s\n' "${TERM_LLM_SCRATCH:-UNSET}"; head -c 25600 /dev/zero | tr '\0' 'U'`,
	}).AddTextResponse("done")

	rtStateless := buildRuntime(t, "", pStateless)
	toolOut = ""
	_, err = rtStateless.RunWithEvents(ctx, false, true, []core.Message{core.UserText("stateless")}, core.Request{
		Model: "mock",
		Tools: rtStateless.engine.Tools().AllSpecs(),
	}, func(ev core.Event) error {
		if ev.Type == core.EventToolExecEnd && ev.ToolCallID == "c2" {
			toolOut = ev.ToolOutput
		}
		return nil
	})
	must.NoErr(t, err)
	if !strings.Contains(toolOut, "env=UNSET") || strings.Contains(toolOut, "[Saved:") {
		t.Fatalf("stateless serve run got scratch integration: %q", toolOut[:min(len(toolOut), 160)])
	}

	// 3. agy-bin runtime never enables scratch on engine/toolMgr.
	agySess := &session.Session{ID: session.NewID(), Provider: "agy-bin", Model: "gemini-4-neon-high", Mode: session.ModeChat}
	must.NoErr(t, store.Create(ctx, agySess))
	rtAgy := buildRuntime(t, agySess.ID, &agyacp.Provider{})
	if rtAgy.engine.SessionScratchEnabled() || rtAgy.toolMgr.ApprovalMgr.ScratchScope() != nil {
		t.Fatal("agy-bin runtime enabled session scratch")
	}
}
