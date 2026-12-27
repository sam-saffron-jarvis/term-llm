package wire_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/scratch"
	scratchwire "github.com/term-llm/term-llm/internal/scratch/wire"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

type offlineReadURLTool struct {
	body string
}

func (t offlineReadURLTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: core.ReadURLToolName,
		Schema: map[string]any{
			"type":       "object",
			"properties": map[string]any{"url": map[string]any{"type": "string"}},
			"required":   []string{"url"},
		},
	}
}
func (t offlineReadURLTool) Preview(json.RawMessage) string { return "url" }
func (t offlineReadURLTool) CodeModeExposure() core.CodeModeExposure {
	return core.CodeModeExposure{Allowed: true}
}
func (t offlineReadURLTool) Execute(ctx context.Context, _ json.RawMessage) (core.ToolOutput, error) {
	out := core.TextOutput(t.body)
	if policy, ok := core.AutoSpillPolicyFromContext(ctx); ok && policy.Recovery != core.SpillRecoveryNone && policy.SaveText != nil && policy.PreviewLimit > 0 && len([]rune(t.body)) > policy.PreviewLimit {
		out.SpillNotice = policy.SaveText(ctx, "txt", t.body, policy.Recovery)
	}
	return out, nil
}

type recordingFileTracker struct {
	changes []filetrack.ChangeRecord
}

func (r *recordingFileTracker) RecordChange(_ context.Context, rec filetrack.ChangeRecord) *core.FileChange {
	r.changes = append(r.changes, rec)
	return &core.FileChange{Path: rec.Path}
}

func (r *recordingFileTracker) RecordAttributedChange(_ context.Context, rec filetrack.ChangeRecord) (*core.FileChange, error) {
	r.changes = append(r.changes, rec)
	return &core.FileChange{Path: rec.Path}, nil
}

func (r *recordingFileTracker) SessionPaths(context.Context, string) []string { return nil }
func (r *recordingFileTracker) MaxFileBytes() int                             { return 1 << 20 }

type stubSharedShellController struct{}

func (stubSharedShellController) Mode(context.Context, string) tools.CollaborativeShellMode {
	return tools.CollaborativeShellMode{Enabled: true, State: tools.CollaborativeShellReady}
}
func (stubSharedShellController) Execute(context.Context, string, tools.SharedShellArgs) (tools.ShellResult, error) {
	return tools.ShellResult{Stdout: strings.Repeat("S", 30*1024), ExitCode: 0}, nil
}
func (stubSharedShellController) Instructions(context.Context, string) string { return "" }

type harness struct {
	t         *testing.T
	cfg       *config.Config
	store     *session.SQLiteStore
	sessionID string
	workDir   string
	provider  *mockprovider.MockProvider
	engine    *engine.Engine
	toolMgr   *tools.ToolManager
	scope     *scratch.Scope
	recorder  *recordingFileTracker
}

func newHarness(t *testing.T, enabledTools []string, cfg *config.Config, opts ...func(*harness)) *harness {
	t.Helper()
	if cfg == nil {
		cfg = &config.Config{}
	}
	workDir := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	t.Cleanup(func() { _ = store.Close() })

	sess := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock"}
	must.NoErr(t, store.Create(t.Context(), sess))

	provider := mockprovider.NewMockProvider("mock")
	reg := engine.NewToolRegistry()
	eng := engine.NewEngine(provider, reg)
	eng.SetMaxToolOutputChars(config.DefaultToolsMaxToolOutputChars)

	toolCfg := &tools.ToolConfig{
		Enabled:    enabledTools,
		BaseDir:    workDir,
		ReadDirs:   []string{workDir},
		WriteDirs:  []string{workDir},
		ShellAllow: []string{"*"},
		Workspace:  "none",
	}
	toolMgr, err := tools.NewToolManager(toolCfg, cfg)
	must.NoErr(t, err)
	t.Cleanup(toolMgr.ApprovalMgr.Close)
	toolMgr.ApprovalMgr.SetApprovalMode(tools.ModeYolo)
	recorder := &recordingFileTracker{}
	toolMgr.Registry.SetFileChangeRecorder(recorder)
	toolMgr.SetupEngine(eng)

	h := &harness{
		t:         t,
		cfg:       cfg,
		store:     store,
		sessionID: sess.ID,
		workDir:   workDir,
		provider:  provider,
		engine:    eng,
		toolMgr:   toolMgr,
		recorder:  recorder,
	}
	for _, fn := range opts {
		fn(h)
	}
	h.scope = scratchwire.Bind(h.cfg, h.store, h.sessionID, h.provider, h.engine, h.toolMgr)
	return h
}

func runToolTurn(t *testing.T, h *harness, ctx context.Context, callID, name string, args map[string]any) core.ToolResult {
	t.Helper()
	h.provider.ResetTurns()
	h.provider.AddToolCall(callID, name, args).AddTextResponse("done")

	var got *core.ToolResult
	h.engine.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		for _, msg := range messages {
			for _, part := range msg.Parts {
				if part.Type == core.PartToolResult && part.ToolResult != nil && part.ToolResult.ID == callID {
					cp := *part.ToolResult
					got = &cp
				}
			}
		}
		return nil
	})

	stream, err := h.engine.Stream(ctx, core.Request{
		Model:     "mock",
		SessionID: h.sessionID,
		Messages:  []core.Message{core.UserText("run tool")},
		Tools:     h.engine.Tools().AllSpecs(),
		MaxTurns:  4,
	})
	must.NoErr(t, err)
	defer stream.Close()
	for {
		ev, err := stream.Recv()
		must.NoErr(t, err)
		if ev.Type == core.EventDone {
			break
		}
		if ev.Type == core.EventError && ev.Err != nil {
			t.Fatalf("engine stream error: %v", ev.Err)
		}
	}
	if got == nil {
		t.Fatalf("missing tool result for %s (%s)", name, callID)
	}
	return *got
}

func TestAcceptanceThresholdsMultibyteTinyOverridesAnd2MiBJSON(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	h := newHarness(t, []string{tools.ShellToolName, tools.ReadFileToolName, tools.GrepToolName, tools.WriteFileToolName}, nil)
	ctx = core.ContextWithSessionID(ctx, h.sessionID)

	// 0. Small result: unchanged, no receipt, no auto dir created.
	small := runToolTurn(t, h, ctx, "c-small", tools.ShellToolName, map[string]any{
		"command": "printf 'hello small\\n'",
	})
	if strings.Contains(small.Content, "[Saved:") || strings.Contains(small.Content, "not saved") {
		t.Fatalf("small result unexpectedly received spill notice: %q", small.Content)
	}
	if _, err := os.Stat(h.scope.AutoDir()); !os.IsNotExist(err) {
		t.Fatalf("small result created auto dir: %v", err)
	}

	// 1. 30 KiB ASCII (engine-only cut: under 50 KiB shell buffer, over 20,000 engine limit).
	res30 := runToolTurn(t, h, ctx, "c-30k", tools.ShellToolName, map[string]any{
		"command": "head -c 30720 /dev/zero | tr '\\0' 'A'",
	})
	if !strings.HasSuffix(res30.Content, "\n[Saved: spill://1.stdout · 30 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]") {
		t.Fatalf("30 KiB result suffix mismatch:\n%s", res30.Content[max(0, len(res30.Content)-140):])
	}
	saved1, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "1.stdout"))
	must.NoErr(t, err)
	if !bytes.Equal(saved1, bytes.Repeat([]byte("A"), 30720)) {
		t.Fatalf("spill://1.stdout exact byte mismatch: len=%d", len(saved1))
	}

	// 2. 80 KiB ASCII (both 50 KiB shell cut and 20,000 engine cut).
	res80 := runToolTurn(t, h, ctx, "c-80k", tools.ShellToolName, map[string]any{
		"command": "head -c 81920 /dev/zero | tr '\\0' 'B'",
	})
	if !strings.HasSuffix(res80.Content, "\n[Saved: spill://2.stdout · 80 KiB; shell: $TERM_LLM_SCRATCH/auto/2.stdout]") {
		t.Fatalf("80 KiB result suffix mismatch:\n%s", res80.Content[max(0, len(res80.Content)-140):])
	}
	saved2, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "2.stdout"))
	must.NoErr(t, err)
	if !bytes.Equal(saved2, bytes.Repeat([]byte("B"), 81920)) {
		t.Fatalf("spill://2.stdout exact byte mismatch: len=%d", len(saved2))
	}

	// 3. Multibyte text: 21,000 2-byte UTF-8 runes = 42,000 bytes (under 50 KiB shell buffer, over 20,000 engine runes).
	multiFile := filepath.Join(h.workDir, "multi.txt")
	multiContent := strings.Repeat("é", 21000)
	must.NoErr(t, os.WriteFile(multiFile, []byte(multiContent), 0o600))
	resMulti := runToolTurn(t, h, ctx, "c-multi", tools.ShellToolName, map[string]any{
		"command": fmt.Sprintf("cat %q", multiFile),
	})
	if !strings.Contains(resMulti.Content, "[Saved: spill://3.stdout · ") {
		t.Fatalf("multibyte result missing receipt: %q", resMulti.Content[max(0, len(resMulti.Content)-140):])
	}
	saved3, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "3.stdout"))
	must.NoErr(t, err)
	if string(saved3) != multiContent {
		t.Fatalf("multibyte exact bytes mismatch: got %d bytes, want %d", len(saved3), len(multiContent))
	}

	// 4. Tiny override: receipt must remain completely intact even with 40-char limit.
	h.engine.SetMaxToolOutputChars(40)
	resTiny := runToolTurn(t, h, ctx, "c-tiny", tools.ShellToolName, map[string]any{
		"command": "printf '0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ'",
	})
	if !strings.HasSuffix(resTiny.Content, "\n[Saved: spill://4.stdout · 62 B; shell: $TERM_LLM_SCRATCH/auto/4.stdout]") {
		t.Fatalf("tiny override clipped or dropped receipt: %q", resTiny.Content)
	}
	h.engine.SetMaxToolOutputChars(config.DefaultToolsMaxToolOutputChars)

	// 5. 2 MiB single-line JSON on stdout + noisy stderr + nonzero exit, parsed via $TERM_LLM_SCRATCH/auto/5.stdout.
	jsonFile := filepath.Join(h.workDir, "big.json")
	var jb strings.Builder
	jb.WriteString(`{"results":[`)
	for i := range 26000 {
		if i > 0 {
			jb.WriteByte(',')
		}
		fmt.Fprintf(&jb, `{"id":%d,"payload":"xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"}`, i)
	}
	jb.WriteString(`]}`)
	if jb.Len() < 2*1024*1024 {
		t.Fatalf("fixture JSON too small: %d", jb.Len())
	}
	must.NoErr(t, os.WriteFile(jsonFile, []byte(jb.String()), 0o600))

	resJSON := runToolTurn(t, h, ctx, "c-json", tools.ShellToolName, map[string]any{
		"command": fmt.Sprintf("cat %q; printf 'warning: noisy stderr\\nwarning: second line\\n' >&2; exit 1", jsonFile),
	})
	if !resJSON.IsError {
		t.Fatal("nonzero exit should preserve IsError=true")
	}
	if !strings.Contains(resJSON.Content, "[Saved: spill://5.stdout · ") || !strings.Contains(resJSON.Content, "spill://5.stderr · ") || !strings.HasSuffix(resJSON.Content, "; shell: $TERM_LLM_SCRATCH/auto/]") {
		t.Fatalf("2 MiB JSON result missing paired stdout+stderr receipt:\n%s", resJSON.Content[max(0, len(resJSON.Content)-180):])
	}
	savedJSON, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "5.stdout"))
	must.NoErr(t, err)
	if string(savedJSON) != jb.String() {
		t.Fatalf("saved JSON mismatch: got %d bytes, want %d", len(savedJSON), jb.Len())
	}
	savedErr, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "5.stderr"))
	must.NoErr(t, err)
	if string(savedErr) != "warning: noisy stderr\nwarning: second line\n" {
		t.Fatalf("saved stderr = %q", string(savedErr))
	}

	// Verify jq (when available) can parse "${TERM_LLM_SCRATCH:?}/auto/5.stdout".
	if _, lookErr := exec.LookPath("jq"); lookErr == nil {
		jqRes := runToolTurn(t, h, ctx, "c-jq", tools.ShellToolName, map[string]any{
			"command": `jq '.results | length' "${TERM_LLM_SCRATCH:?}/auto/5.stdout"`,
		})
		if jqRes.IsError || !strings.Contains(jqRes.Content, "26000") {
			t.Fatalf("jq over 2 MiB spill failed: %+v", jqRes)
		}
	}
}

func TestAcceptanceDirectVsNestedURLRecoveryRoutesAgyAndNoSession(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	largePage := strings.Repeat("P", 25000) + "\n\n[Content truncated at 50,000 characters]"
	readURL := offlineReadURLTool{body: largePage}

	t.Run("direct read_url spills while nested Code Mode read_url does not and manual spill write works", func(t *testing.T) {
		h := newHarness(t, []string{tools.CodeExecToolName, tools.ReadFileToolName, tools.WriteFileToolName}, nil, func(h *harness) {
			h.engine.RegisterTool(readURL)
		})
		t.Cleanup(h.engine.CloseCodeMode)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)

		// Direct read_url -> auto-saves spill://1.txt with exact extracted text (including upstream truncation notice).
		// Local shell is not enabled here, so the receipt must not advertise a shell path hint.
		direct := runToolTurn(t, h, sctx, "c-url-direct", core.ReadURLToolName, map[string]any{"url": "https://93.184.216.34/"})
		if !strings.Contains(direct.Content, "[Saved: spill://1.txt · ") || strings.Contains(direct.Content, "TERM_LLM_SCRATCH") {
			t.Fatalf("direct read_url receipt mismatch: %q", direct.Content[max(0, len(direct.Content)-140):])
		}
		got, err := os.ReadFile(filepath.Join(h.scope.AutoDir(), "1.txt"))
		must.NoErr(t, err)
		if string(got) != largePage {
			t.Fatalf("spill://1.txt content mismatch: len=%d, want %d", len(got), len(largePage))
		}

		// Nested Code Mode call to read_url must NOT auto-save, while deliberate write_file("spill://page.md") succeeds!
		code := `
const page = await tools.read_url({url: "https://93.184.216.34/"});
if (page.isError || page.timedOut) throw Error("fetch failed");
if (page.text.includes("[Saved:")) throw Error("nested read_url auto-saved!");
const saved = await tools.write_file({path: "spill://page.md", content: page.text.slice(0, 100)});
if (saved.isError || saved.timedOut) throw Error("write failed: " + saved.text);
text({saved: saved.text, len: page.text.length});
`
		codeRes := runToolTurn(t, h, sctx, "c-cm", tools.CodeExecToolName, map[string]any{"code": code})
		if codeRes.IsError || !strings.Contains(core.ToolResultTextContent(&codeRes), "Wrote 100 bytes to spill://page.md") {
			t.Fatalf("Code Mode deliberate spill write failed: %+v", codeRes)
		}
		if _, err := os.Stat(filepath.Join(h.scope.AutoDir(), "2.txt")); !os.IsNotExist(err) {
			t.Fatalf("nested read_url unexpectedly created auto/2.txt: %v", err)
		}
		// Read back manual spill file.
		readBack := runToolTurn(t, h, sctx, "c-read-page", tools.ReadFileToolName, map[string]any{"path": "spill://page.md"})
		if readBack.IsError || !strings.Contains(readBack.Content, strings.Repeat("P", 100)) {
			t.Fatalf("read_file spill://page.md = %+v", readBack)
		}
	})

	t.Run("no permitted recovery route disables auto-save", func(t *testing.T) {
		h := newHarness(t, nil, nil, func(h *harness) {
			h.engine.RegisterTool(readURL)
		})
		sctx := core.ContextWithSessionID(ctx, h.sessionID)
		res := runToolTurn(t, h, sctx, "c-no-route", core.ReadURLToolName, map[string]any{"url": "https://93.184.216.34/"})
		if strings.Contains(res.Content, "[Saved:") {
			t.Fatalf("auto-saved without permitted recovery route: %q", res.Content[max(0, len(res.Content)-120):])
		}
		if _, err := os.Stat(h.scope.AutoDir()); !os.IsNotExist(err) {
			t.Fatalf("auto dir created without recovery route: %v", err)
		}
	})

	t.Run("shell-only recovery route shows shell path", func(t *testing.T) {
		h := newHarness(t, []string{tools.ShellToolName}, nil)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)
		res := runToolTurn(t, h, sctx, "c-shell-only", tools.ShellToolName, map[string]any{
			"command": "head -c 25600 /dev/zero | tr '\\0' 'Q'",
		})
		if !strings.HasSuffix(res.Content, "\n[Saved: $TERM_LLM_SCRATCH/auto/1.stdout · 25 KiB]") {
			t.Fatalf("shell-only receipt = %q", res.Content[max(0, len(res.Content)-120):])
		}
	})

	t.Run("shared shell gets no scratch auto-save", func(t *testing.T) {
		h := newHarness(t, []string{tools.ShellToolName}, nil)
		h.toolMgr.Registry.SetCollaborativeShellController(stubSharedShellController{}, tools.ShellRoutingControllerRequired)
		h.toolMgr.ApprovalMgr.SetApprovalMode(tools.ModeYolo)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)
		sctx = tools.ContextWithCollaborativeShellRunBinding(sctx, tools.CollaborativeShellRunBinding{Required: true, ShellID: "shared-1"})

		res := runToolTurn(t, h, sctx, "c-shared", tools.ShellToolName, map[string]any{"command": "echo big"})
		if strings.Contains(res.Content, "[Saved:") {
			t.Fatalf("shared shell received spill receipt: %q", res.Content[max(0, len(res.Content)-120):])
		}
	})

	t.Run("agy-bin provider and no-session strip TERM_LLM_SCRATCH and disable scratch", func(t *testing.T) {
		t.Setenv(scratch.EnvVar, "/tmp/inherited-bogus")

		// agy-bin opt-out
		hAgy := newHarness(t, []string{tools.ShellToolName, tools.WriteFileToolName}, nil)
		scratchwire.Bind(hAgy.cfg, hAgy.store, hAgy.sessionID, &agyacp.Provider{}, hAgy.engine, hAgy.toolMgr)
		sctx := core.ContextWithSessionID(ctx, hAgy.sessionID)

		envRes := runToolTurn(t, hAgy, sctx, "c-agy-env", tools.ShellToolName, map[string]any{
			"command": `printf 'val=%s\n' "${TERM_LLM_SCRATCH:-UNSET}"`,
			"env":     map[string]string{scratch.EnvVar: "/tmp/model-supplied-bogus"},
		})
		if !strings.Contains(envRes.Content, "val=UNSET") {
			t.Fatalf("agy-bin leaked TERM_LLM_SCRATCH: %q", envRes.Content)
		}
		writeRes := runToolTurn(t, hAgy, sctx, "c-agy-write", tools.WriteFileToolName, map[string]any{
			"path": "spill://page.md", "content": "nope",
		})
		if !writeRes.IsError {
			t.Fatalf("agy-bin write_file spill://page.md succeeded: %+v", writeRes)
		}

		// --no-session (NoopStore)
		hNoSess := newHarness(t, []string{tools.ShellToolName, tools.WriteFileToolName}, nil)
		scratchwire.Bind(hNoSess.cfg, &session.NoopStore{}, hNoSess.sessionID, hNoSess.provider, hNoSess.engine, hNoSess.toolMgr)
		envNoSess := runToolTurn(t, hNoSess, core.ContextWithSessionID(ctx, hNoSess.sessionID), "c-nosess-env", tools.ShellToolName, map[string]any{
			"command": `printf 'val=%s\n' "${TERM_LLM_SCRATCH:-UNSET}"`,
		})
		if !strings.Contains(envNoSess.Content, "val=UNSET") {
			t.Fatalf("no-session leaked TERM_LLM_SCRATCH: %q", envNoSess.Content)
		}
	})
}

func TestAcceptanceNoPromptPermissionsRejectAutoWriteNoDiffNoRerankAndChildIsolation(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	// Produce an overflow with stdout + stderr first, then drop strictly to ModePrompt
	// with no TTY / no callbacks before exercising read_file, grep, and write_file.
	h := newHarness(t, []string{tools.ShellToolName, tools.ReadFileToolName, tools.GrepToolName, tools.WriteFileToolName}, nil)
	sctx := core.ContextWithSessionID(ctx, h.sessionID)

	spillRes := runToolTurn(t, h, sctx, "c-gen", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'X'; printf 'line1\\nwarning: needle here\\nline3\\n' >&2",
	})
	if !strings.Contains(spillRes.Content, "[Saved: spill://1.stdout · ") || !strings.Contains(spillRes.Content, "spill://1.stderr · ") {
		t.Fatalf("expected spill receipt, got %q", spillRes.Content[max(0, len(spillRes.Content)-140):])
	}

	// Switch to strict ModePrompt with nil PromptUIFunc / nil PromptFunc (no --yolo, no TTY!).
	h.toolMgr.ApprovalMgr.SetApprovalMode(tools.ModePrompt)
	h.toolMgr.ApprovalMgr.PromptUIFunc = nil
	h.toolMgr.ApprovalMgr.PromptFunc = nil

	// Admitted read_file, grep, and write_file operate on own scratch without prompting!
	rf := runToolTurn(t, h, sctx, "c-rf", tools.ReadFileToolName, map[string]any{"path": "spill://1.stderr", "start_line": 2, "end_line": 2})
	if rf.IsError || !strings.Contains(rf.Content, "warning: needle here") {
		t.Fatalf("read_file spill://1.stderr without TTY failed: %+v", rf)
	}

	gr := runToolTurn(t, h, sctx, "c-grep", tools.GrepToolName, map[string]any{"path": "spill://1.stderr", "pattern": "needle", "context_lines": 1})
	if gr.IsError || !strings.Contains(gr.Content, "warning: needle here") {
		t.Fatalf("grep spill://1.stderr without TTY failed: %+v", gr)
	}

	// Manual write_file succeeds without prompting AND does NOT record project file changes or diffs!
	h.recorder.changes = nil
	wf := runToolTurn(t, h, sctx, "c-wf", tools.WriteFileToolName, map[string]any{"path": "spill://page.md", "content": "saved note\n"})
	if wf.IsError || len(wf.Diffs) != 0 || len(h.recorder.changes) != 0 {
		t.Fatalf("write_file spill://page.md unexpected error/diff/tracking: res=%+v changes=%+v", wf, h.recorder.changes)
	}

	// Reject writes to spill://1.stdout AND direct resolved <sessionDir>/auto/1.stdout!
	badAutoURI := runToolTurn(t, h, sctx, "c-bad-uri", tools.WriteFileToolName, map[string]any{"path": "spill://1.stdout", "content": "overwrite"})
	if !badAutoURI.IsError {
		t.Fatalf("write_file spill://1.stdout succeeded: %+v", badAutoURI)
	}
	badAutoPath := runToolTurn(t, h, sctx, "c-bad-path", tools.WriteFileToolName, map[string]any{
		"path": filepath.Join(h.scope.AutoDir(), "1.stdout"), "content": "overwrite",
	})
	if !badAutoPath.IsError {
		t.Fatalf("write_file resolved auto/1.stdout succeeded: %+v", badAutoPath)
	}

	// Child agent with SetParent(parent.CloneForAgentRun) must NOT gain permission to read parent's scratch!
	parentSnapshot := h.toolMgr.ApprovalMgr.CloneForAgentRun(h.sessionID)
	childApproval := tools.NewApprovalManager(tools.NewToolPermissions())
	childApproval.SetApprovalMode(tools.ModePrompt)
	must.NoErr(t, childApproval.SetParent(parentSnapshot))
	childRead := tools.NewReadFileTool(childApproval, tools.DefaultOutputLimits())
	args, _ := json.Marshal(tools.ReadFileArgs{Path: filepath.Join(h.scope.AutoDir(), "1.stderr")})
	childOut, err := childRead.Execute(sctx, args)
	must.NoErr(t, err)
	if !childOut.IsError {
		t.Fatalf("child agent gained permission to read parent's scratch dir: %+v", childOut)
	}
}

func TestAcceptanceDisabledVerificationFailedAndRejectAutoBeforeFirstSpill(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	t.Run("disabled scratch fails write_file without creating ./spill:/page.md", func(t *testing.T) {
		disabled := false
		cfg := &config.Config{Tools: config.ToolsConfig{Spill: config.SpillConfig{Enabled: &disabled}}}
		h := newHarness(t, []string{tools.WriteFileToolName, tools.EditFileToolName, tools.GlobToolName}, cfg)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)

		for _, tc := range []struct {
			tool string
			args map[string]any
		}{
			{tools.WriteFileToolName, map[string]any{"path": "spill://page.md", "content": "x"}},
			{tools.EditFileToolName, map[string]any{"path": "spill://page.md", "old_text": "a", "new_text": "b"}},
			{tools.GlobToolName, map[string]any{"path": "spill://page.md", "pattern": "*"}},
		} {
			res := runToolTurn(t, h, sctx, "c-"+tc.tool, tc.tool, tc.args)
			if !res.IsError {
				t.Fatalf("%s on spill://page.md succeeded when disabled: %+v", tc.tool, res)
			}
		}
		if _, err := os.Stat(filepath.Join(h.workDir, "spill:")); !os.IsNotExist(err) {
			t.Fatalf("./spill: was created in workspace: %v", err)
		}
	})

	t.Run("verification failed never creates ./spill:/page.md", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix permissions verification")
		}
		badTmp := t.TempDir()
		t.Setenv("TMPDIR", badTmp)
		userRoot := scratch.DefaultUserRoot()
		must.NoErr(t, os.Mkdir(userRoot, 0o777))
		must.NoErr(t, os.Chmod(userRoot, 0o777))

		h := newHarness(t, []string{tools.WriteFileToolName}, nil)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)
		res := runToolTurn(t, h, sctx, "c-unverified", tools.WriteFileToolName, map[string]any{"path": "spill://page.md", "content": "x"})
		if !res.IsError {
			t.Fatalf("write_file succeeded with compromised user root: %+v", res)
		}
		if _, err := os.Stat(filepath.Join(h.workDir, "spill:")); !os.IsNotExist(err) {
			t.Fatalf("./spill: was created on verification failure: %v", err)
		}
	})

	t.Run("reject spill://auto before first spill and confirm first spill succeeds as 1.stdout", func(t *testing.T) {
		h := newHarness(t, []string{tools.ShellToolName, tools.ReadFileToolName, tools.WriteFileToolName}, nil)
		sctx := core.ContextWithSessionID(ctx, h.sessionID)

		wAuto := runToolTurn(t, h, sctx, "c-wauto", tools.WriteFileToolName, map[string]any{"path": "spill://auto", "content": "bad"})
		if !wAuto.IsError {
			t.Fatalf("write_file spill://auto succeeded: %+v", wAuto)
		}
		rAuto := runToolTurn(t, h, sctx, "c-rauto", tools.ReadFileToolName, map[string]any{"path": "spill://auto"})
		if !rAuto.IsError {
			t.Fatalf("read_file spill://auto succeeded: %+v", rAuto)
		}

		first := runToolTurn(t, h, sctx, "c-first", tools.ShellToolName, map[string]any{
			"command": "head -c 25600 /dev/zero | tr '\\0' 'Z'",
		})
		if !strings.HasSuffix(first.Content, "\n[Saved: spill://1.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]") {
			t.Fatalf("first spill after rejected spill://auto = %q", first.Content[max(0, len(first.Content)-140):])
		}
	})
}

func TestAcceptanceForkInheritanceAndNoManualFallbackAfterScratchLoss(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	parent := newHarness(t, []string{tools.ShellToolName, tools.ReadFileToolName, tools.WriteFileToolName}, nil)
	pctx := core.ContextWithSessionID(ctx, parent.sessionID)

	// Parent creates spill://1.stdout.
	p1 := runToolTurn(t, parent, pctx, "p-1", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'P'",
	})
	if !strings.Contains(p1.Content, "[Saved: spill://1.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]") {
		t.Fatalf("parent first spill = %q", p1.Content[max(0, len(p1.Content)-140):])
	}

	// Fork parent session in the same store.
	branch, err := parent.store.CreateBranch(ctx, parent.sessionID, session.CreateBranchOptions{})
	must.NoErr(t, err)
	forkID := branch.Session.ID

	// Build fork runtime sharing the same SQLiteStore.
	forkProv := mockprovider.NewMockProvider("mock")
	forkEng := engine.NewEngine(forkProv, engine.NewToolRegistry())
	forkEng.SetMaxToolOutputChars(config.DefaultToolsMaxToolOutputChars)
	forkToolMgr, err := tools.NewToolManager(&tools.ToolConfig{
		Enabled:    []string{tools.ShellToolName, tools.ReadFileToolName},
		BaseDir:    parent.workDir,
		ShellAllow: []string{"*"},
		Workspace:  "none",
	}, parent.cfg)
	must.NoErr(t, err)
	t.Cleanup(forkToolMgr.ApprovalMgr.Close)
	forkToolMgr.ApprovalMgr.SetApprovalMode(tools.ModePrompt)
	forkToolMgr.SetupEngine(forkEng)
	forkScope := scratchwire.Bind(parent.cfg, parent.store, forkID, forkProv, forkEng, forkToolMgr)
	forkH := &harness{t: t, cfg: parent.cfg, store: parent.store, sessionID: forkID, workDir: parent.workDir, provider: forkProv, engine: forkEng, toolMgr: forkToolMgr, scope: forkScope}
	fctx := core.ContextWithSessionID(ctx, forkID)

	// Fork cannot read spill://1.stdout OR parent's resolved path!
	fReadURI := runToolTurn(t, forkH, fctx, "f-r1", tools.ReadFileToolName, map[string]any{"path": "spill://1.stdout"})
	if !fReadURI.IsError {
		t.Fatalf("fork read spill://1.stdout succeeded: %+v", fReadURI)
	}
	fReadParent := runToolTurn(t, forkH, fctx, "f-rparent", tools.ReadFileToolName, map[string]any{"path": filepath.Join(parent.scope.AutoDir(), "1.stdout")})
	if !fReadParent.IsError {
		t.Fatalf("fork gained permission to read parent's scratch dir: %+v", fReadParent)
	}

	// Fork's first spill gets 2.stdout!
	forkToolMgr.ApprovalMgr.SetApprovalMode(tools.ModeYolo)
	f1 := runToolTurn(t, forkH, fctx, "f-s1", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'F'",
	})
	if !strings.Contains(f1.Content, "[Saved: spill://2.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/2.stdout]") {
		t.Fatalf("fork first spill = %q, want spill://2.stdout", f1.Content[max(0, len(f1.Content)-140):])
	}

	// Parent's spill://1.stdout is still intact and unchanged.
	pCheck := runToolTurn(t, parent, pctx, "p-check", tools.ReadFileToolName, map[string]any{"path": "spill://1.stdout", "start_line": 1, "end_line": 1})
	if pCheck.IsError || !strings.Contains(pCheck.Content, "PPPP") {
		t.Fatalf("parent spill://1.stdout damaged: %+v", pCheck)
	}

	// Delete auto/1.stdout, create a manual 1.stdout, then lose all scratch and resume:
	// spill://1.stdout must remain unavailable throughout and next spill must be 2.stdout!
	must.NoErr(t, os.Remove(filepath.Join(parent.scope.AutoDir(), "1.stdout")))
	must.NoErr(t, os.WriteFile(filepath.Join(parent.scope.Dir(), "1.stdout"), []byte("manual-spoof"), 0o600))
	pMissing1 := runToolTurn(t, parent, pctx, "p-miss1", tools.ReadFileToolName, map[string]any{"path": "spill://1.stdout"})
	if !pMissing1.IsError {
		t.Fatalf("spill://1.stdout fell back to manual 1.stdout: %+v", pMissing1)
	}

	must.NoErr(t, os.RemoveAll(parent.scope.Dir()))
	pMissing2 := runToolTurn(t, parent, pctx, "p-miss2", tools.ReadFileToolName, map[string]any{"path": "spill://1.stdout"})
	if !pMissing2.IsError {
		t.Fatalf("spill://1.stdout available after scratch wipe: %+v", pMissing2)
	}
	pNext := runToolTurn(t, parent, pctx, "p-next", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'N'",
	})
	if !strings.Contains(pNext.Content, "[Saved: spill://2.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/2.stdout]") {
		t.Fatalf("resumed parent after scratch loss recycled number: %q", pNext.Content[max(0, len(pNext.Content)-140):])
	}
}

func TestAcceptanceParallelSpillsTimeoutAndClearResumeVsDelete(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := t.Context()

	h := newHarness(t, []string{tools.ShellToolName, tools.ReadFileToolName}, nil)
	sctx := core.ContextWithSessionID(ctx, h.sessionID)

	// Parallel batch of 3 overflowing shell calls must get distinct numbers 1, 2, 3.
	h.provider.ResetTurns()
	h.provider.AddTurn(mockprovider.MockTurn{
		ToolCalls: []core.ToolCall{
			{ID: "par-1", Name: tools.ShellToolName, Arguments: json.RawMessage(`{"command":"head -c 25600 /dev/zero | tr '\\0' '1'"}`)},
			{ID: "par-2", Name: tools.ShellToolName, Arguments: json.RawMessage(`{"command":"head -c 25600 /dev/zero | tr '\\0' '2'"}`)},
			{ID: "par-3", Name: tools.ShellToolName, Arguments: json.RawMessage(`{"command":"head -c 25600 /dev/zero | tr '\\0' '3'"}`)},
		},
	}).AddTextResponse("done")

	var parallelResults []core.ToolResult
	h.engine.SetTurnCompletedCallback(func(_ context.Context, _ int, messages []core.Message, _ core.TurnMetrics) error {
		for _, msg := range messages {
			for _, part := range msg.Parts {
				if part.Type == core.PartToolResult && part.ToolResult != nil {
					parallelResults = append(parallelResults, *part.ToolResult)
				}
			}
		}
		return nil
	})
	stream, err := h.engine.Stream(sctx, core.Request{
		Model:             "mock",
		SessionID:         h.sessionID,
		Messages:          []core.Message{core.UserText("parallel")},
		Tools:             h.engine.Tools().AllSpecs(),
		ParallelToolCalls: true,
		MaxTurns:          4,
	})
	must.NoErr(t, err)
	for {
		ev, err := stream.Recv()
		must.NoErr(t, err)
		if ev.Type == core.EventDone {
			break
		}
	}
	stream.Close()

	if len(parallelResults) != 3 {
		t.Fatalf("got %d parallel results, want 3", len(parallelResults))
	}
	seenReceipts := map[string]bool{}
	for _, r := range parallelResults {
		idx := strings.LastIndex(r.Content, "[Saved: spill://")
		if idx < 0 {
			t.Fatalf("parallel result missing receipt: %q", r.Content[max(0, len(r.Content)-100):])
		}
		receipt := r.Content[idx:]
		if seenReceipts[receipt] {
			t.Fatalf("duplicate receipt in parallel batch: %q", receipt)
		}
		seenReceipts[receipt] = true
	}

	// Timeout after overflowing must discard staging, preserve TimedOut/IsError, and emit not-saved notice.
	timeoutRes := runToolTurn(t, h, sctx, "c-timeout", tools.ShellToolName, map[string]any{
		"command":         "head -c 65536 /dev/zero | tr '\\0' 'T'; sleep 5",
		"timeout_seconds": 1,
	})
	if !timeoutRes.IsError || !strings.Contains(timeoutRes.Content, "[Command timed out]") || !strings.Contains(timeoutRes.Content, "[Full output not saved: command timed out]") {
		t.Fatalf("timeout result = %+v", timeoutRes)
	}
	entries, err := os.ReadDir(h.scope.AutoDir())
	must.NoErr(t, err)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".stage-") {
			t.Fatalf("leftover staging file after timeout: %s", e.Name())
		}
	}

	// Simulate TUI /clear -> new session B starts at 1; switching away leaves A's scratch intact;
	// resuming A reuses A's files and durable counter; deleting A removes A's scratch dir!
	sessA := h.sessionID
	dirA := h.scope.Dir()
	sessB := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock"}
	must.NoErr(t, h.store.Create(ctx, sessB))
	h.sessionID = sessB.ID
	h.scope = scratchwire.Bind(h.cfg, h.store, sessB.ID, h.provider, h.engine, h.toolMgr)
	bRes := runToolTurn(t, h, core.ContextWithSessionID(ctx, sessB.ID), "b-1", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'B'",
	})
	if !strings.Contains(bRes.Content, "[Saved: spill://1.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/1.stdout]") {
		t.Fatalf("cleared session B did not start at 1: %q", bRes.Content[max(0, len(bRes.Content)-140):])
	}
	if _, err := os.Stat(filepath.Join(dirA, "auto", "1.stdout")); err != nil {
		t.Fatalf("switching away via /clear deleted session A scratch: %v", err)
	}

	// Resume session A: counter continues at 4 (1,2,3 were used above).
	h.sessionID = sessA
	h.scope = scratchwire.Bind(h.cfg, h.store, sessA, h.provider, h.engine, h.toolMgr)
	aRes := runToolTurn(t, h, core.ContextWithSessionID(ctx, sessA), "a-resume", tools.ShellToolName, map[string]any{
		"command": "head -c 25600 /dev/zero | tr '\\0' 'A'",
	})
	if !strings.Contains(aRes.Content, "[Saved: spill://4.stdout · 25 KiB; shell: $TERM_LLM_SCRATCH/auto/4.stdout]") {
		t.Fatalf("resumed session A did not continue durable counter at 4: %q", aRes.Content[max(0, len(aRes.Content)-140):])
	}

	// Delete session A -> removes A's scratch dir while leaving B's intact.
	must.NoErr(t, h.store.Delete(ctx, sessA))
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("session A scratch dir survived Delete: %v", err)
	}
	// Verify StartupSweep runs safely without touching B's fresh files.
	scratchwire.StartupSweep(h.cfg, h.store)
	dirB := scratch.SessionDirPath("", mustStoreID(t, h.store), sessB.ID)
	if _, err := os.Stat(filepath.Join(dirB, "auto", "1.stdout")); err != nil {
		t.Fatalf("session B scratch damaged after A delete + StartupSweep: %v", err)
	}
	_ = time.Second
}

func mustStoreID(t *testing.T, store session.Store) string {
	t.Helper()
	id, ok := session.ScratchStoreIdentity(store)
	if !ok {
		t.Fatal("ScratchStoreIdentity failed")
	}
	return id
}
