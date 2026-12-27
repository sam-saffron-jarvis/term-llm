package chat

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/agyacp"
	"github.com/term-llm/term-llm/internal/scratch"
	scratchwire "github.com/term-llm/term-llm/internal/scratch/wire"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestClearFallbackAndReplaceEngineRebindSessionScratch(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	ctx := context.Background()

	dbPath := filepath.Join(t.TempDir(), "sessions.db")
	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: dbPath})
	must.NoErr(t, err)
	defer store.Close()

	cfg := &config.Config{}
	prov := mockprovider.NewMockProvider("mock")
	eng := engine.NewEngine(prov, engine.NewToolRegistry())
	toolMgr, err := tools.NewToolManager(&tools.ToolConfig{
		Enabled:   []string{tools.ReadFileToolName, tools.WriteFileToolName},
		Workspace: "none",
	}, cfg)
	must.NoErr(t, err)
	defer toolMgr.ApprovalMgr.Close()
	toolMgr.SetupEngine(eng)

	sessA := &session.Session{ID: session.NewID(), Provider: "mock", Model: "mock", Mode: session.ModeChat}
	must.NoErr(t, store.Create(ctx, sessA))
	scopeA := scratchwire.Bind(cfg, store, sessA.ID, prov, eng, toolMgr)
	if scopeA == nil {
		t.Fatal("initial scratch scope nil")
	}
	dirA, err := scopeA.EnsureDir()
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(filepath.Join(dirA, "keep.txt"), []byte("from-A"), 0o600))

	m := newCmdTestModel(store)
	m.config = cfg
	m.provider = prov
	m.engine = eng
	m.toolMgr = toolMgr
	m.sess = sessA

	// Fallback /clear starts a new session B, rebinds scratch to B, and preserves A's scratch on disk.
	m.cmdClear()
	sessB := m.SessionID()
	if sessB == "" || sessB == sessA.ID {
		t.Fatalf("/clear did not create new session: A=%q B=%q", sessA.ID, sessB)
	}
	scopeB := toolMgr.ApprovalMgr.ScratchScope()
	if scopeB == nil || scopeB.SessionID() != sessB || scopeB.Dir() == dirA {
		t.Fatalf("scope after /clear = %+v, want distinct scope for %q", scopeB, sessB)
	}
	if _, err := os.Stat(filepath.Join(dirA, "keep.txt")); err != nil {
		t.Fatalf("/clear deleted previous session's scratch: %v", err)
	}

	// Switching provider to agy-bin via replaceEngine clears scratch integration.
	m.provider = &agyacp.Provider{}
	m.replaceEngine(engine.NewEngine(m.provider, eng.Tools()))
	if m.engine.SessionScratchEnabled() || toolMgr.ApprovalMgr.ScratchScope() != nil {
		t.Fatal("switching to agy-bin via replaceEngine did not clear session scratch")
	}

	// Switching back to mock provider re-enables scratch for session B.
	m.provider = prov
	m.replaceEngine(engine.NewEngine(m.provider, eng.Tools()))
	if !m.engine.SessionScratchEnabled() || toolMgr.ApprovalMgr.ScratchScope() == nil || toolMgr.ApprovalMgr.ScratchScope().SessionID() != sessB {
		t.Fatal("switching back from agy-bin did not restore session scratch")
	}

	// Deleting session A removes A's scratch dir.
	must.NoErr(t, store.Delete(ctx, sessA.ID))
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("session A scratch survived Delete: %v", err)
	}
	_ = scratch.EnvVar
}
