package chat

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/runtime/approval"
	"github.com/term-llm/term-llm/internal/app/runtime/bootstrap"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/authoridentity"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestChatRuntimeResumeKeepsActualModelHandoverAndCleanup(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	must.NoErr(t, os.MkdirAll(cfgDir, 0700))
	must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(`default_provider: debug
providers:
  debug:
    model: fast
sessions:
  enabled: true
skills:
  enabled: false
chat:
  terminal_title: off
`), 0600))
	dbPath := filepath.Join(t.TempDir(), "override.db")
	store, err := session.NewStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	sess := &session.Session{ID: session.NewID(), Provider: "debug:fast", ProviderKey: "debug", Model: "fast", CWD: t.TempDir(), Mode: session.ModeChat, ApprovalMode: session.ApprovalModePrompt, Tools: tools.ReadFileToolName}
	must.NoErr(t, store.Create(context.Background(), sess))
	must.NoErr(t, store.Close())
	t.Cleanup(appserve.SwapProcessSessionInputs(appserve.NewSessionInputCoordinator()))
	r := testInvocation()
	r.user = &authoridentity.Selection{}
	must.NoErr(t, r.user.Set("initial user"))
	r.opts.Provider = "debug:slow" // Resume must use the actual persisted model instead.
	r.opts.Tools, r.opts.Changed.Tools = tools.ReadFileToolName, true
	r.deps.SessionStore.DBPath = dbPath
	r.deps.MemoryPaths.DBPath = filepath.Join(t.TempDir(), "memory.db")
	r.deps.LoadConfig = bootstrap.LoadConfigWithSetup
	r.deps.CreateDebugLogger = bootstrap.CreateDebugLogger
	r.deps.StdoutIsTerminal = func() bool { return false }
	r.deps.ResolveApproval = func(cfg *config.Config, persisted *session.SessionApprovalMode, carried *tools.ApprovalMode, _ string) (approval.ResolvedMode, error) {
		return approval.Resolve(approval.ResolutionInput{Surface: approval.SurfaceChat, Config: cfg, Session: persisted, CLI: carried})
	}
	carried := tools.ModeYolo
	r.handoverApproval = &carried
	rt, err := r.buildChatSessionRuntime(context.Background(), chatSessionLaunch{resumeRequested: true, resumeID: sess.ID}, nil)
	must.NoErr(t, err)
	t.Cleanup(rt.cleanupResources)
	must.NoErr(t, rt.model.SetUser("subsequent user"))
	if r.user.Name() != "subsequent user" {
		t.Fatal("chat runtime did not bind invocation user selection")
	}
	if rt.sess.ID != sess.ID || rt.sess.Model != "fast" || rt.sess.ProviderKey != "debug" || rt.model.SessionID() != sess.ID {
		t.Fatalf("actual resume=%+v", rt.sess)
	}
	if rt.model.ApprovalModeRequested() != carried || r.opts.Yolo != true {
		t.Fatalf("handover approval=%v options=%+v", rt.model.ApprovalModeRequested(), r.opts)
	}
	// Workspace roots are canonicalized; temporary paths may contain symlinks
	// (for example /var on macOS).
	workspace, err := filepath.EvalSymlinks(sess.CWD)
	must.NoErr(t, err)
	if rt.toolMgr == nil || rt.toolMgr.BaseDir() != workspace || rt.model.CurrentAgentMentionEngine() == nil {
		t.Fatalf("runtime lost workspace or live engine: manager=%v base=%q want=%q engine=%v", rt.toolMgr != nil, rt.toolMgr.BaseDir(), workspace, rt.model.CurrentAgentMentionEngine() != nil)
	}
	// After a restart, the next process must know what this one sent.
	rt.model.CurrentAgentMentionEngine().SessionRecords().Save(sess.ID, "probe", "kept")
	var kept string
	if !(core.SessionRecords{Store: session.EngineRecords(rt.store)}).Load(sess.ID, "probe", &kept) || kept != "kept" {
		t.Fatalf("session storage has %q, want what the chat's engine saved", kept)
	}
	rt.cleanupResources()
	rt.cleanupResources() // Ownership handoffs can converge; cleanup remains once-guarded.
	if _, err := rt.store.Get(context.Background(), sess.ID); err == nil {
		t.Fatal("runtime cleanup did not close its store")
	}
}
