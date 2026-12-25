package serve

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestServeSessionDoesNotTrustPersistedDaemonCWD(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	staleDaemonCWD := t.TempDir()
	trustedRoot := newGitRepoForBindingTest(t)
	now := time.Now()
	sess := &session.Session{ID: "web-stale-cwd", Provider: "mock", Model: "model", Mode: session.ModeChat, Origin: session.OriginWeb, CWD: staleDaemonCWD, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, sess))
	toolMgr, err := tools.NewToolManager(&tools.ToolConfig{Enabled: []string{tools.ReadFileToolName}, BaseDir: staleDaemonCWD, PrimaryWorkspace: staleDaemonCWD}, &config.Config{})
	must.NoErr(t, err)
	rt := &serveRuntime{toolMgr: toolMgr}
	server := &serveServer{
		cfg:            serveServerConfig{ui: true},
		store:          store,
		worktreeRootFn: func() (string, error) { return trustedRoot, nil },
	}
	must.NoErr(t, server.ensureRuntimeBaseDirForSession(ctx, sess.ID, rt))
	if capabilities := toolMgr.ApprovalMgr.WorkspaceCapabilities(); len(capabilities) != 0 {
		t.Fatalf("serve trusted persisted daemon cwd: %#v", capabilities)
	}
	if toolMgr.BaseDir() != "" {
		t.Fatalf("serve retained stale BaseDir %q", toolMgr.BaseDir())
	}
}

func TestServeSessionDoesNotImplicitlyBindOutsideWebUIOrigin(t *testing.T) {
	ctx := context.Background()
	root := newGitRepoForBindingTest(t)
	for _, tc := range []struct {
		name   string
		ui     bool
		origin session.SessionOrigin
	}{
		{name: "api only", ui: false, origin: session.OriginWeb},
		{name: "unbound web session", ui: true, origin: session.OriginWeb},
		{name: "non web session", ui: true, origin: session.OriginTUI},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := sessiontest.New(t)
			now := time.Now()
			sess := &session.Session{ID: "unbound", Provider: "mock", Model: "model", Mode: session.ModeChat, Origin: tc.origin, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
			must.NoErr(t, store.Create(ctx, sess))
			toolMgr, err := tools.NewToolManager(&tools.ToolConfig{Enabled: []string{tools.ReadFileToolName}, BaseDir: root, PrimaryWorkspace: root, RequireExplicitWorkingDir: true}, &config.Config{})
			must.NoErr(t, err)
			server := &serveServer{cfg: serveServerConfig{ui: tc.ui}, store: store, worktreeRootFn: func() (string, error) { return root, nil }}
			must.NoErr(t, server.ensureRuntimeBaseDirForSession(ctx, sess.ID, &serveRuntime{toolMgr: toolMgr}))
			if toolMgr.BaseDir() != "" {
				t.Fatalf("implicitly bound BaseDir %q", toolMgr.BaseDir())
			}
		})
	}
}

func TestServeSessionRestoresPersistedValidatedWebRoot(t *testing.T) {
	ctx := context.Background()
	store := sessiontest.New(t)
	root := newGitRepoForBindingTest(t)
	now := time.Now()
	sess := &session.Session{ID: "web-root", Provider: "mock", Model: "model", Mode: session.ModeChat, Origin: session.OriginWeb, CWD: root, CreatedAt: now, UpdatedAt: now, Status: session.StatusActive}
	must.NoErr(t, store.Create(ctx, sess))
	toolMgr, err := tools.NewToolManager(&tools.ToolConfig{Enabled: []string{tools.ReadFileToolName}, RequireExplicitWorkingDir: true}, &config.Config{})
	must.NoErr(t, err)
	rt := &serveRuntime{toolMgr: toolMgr}
	server := &serveServer{
		cfg:            serveServerConfig{ui: true},
		store:          store,
		worktreeRootFn: func() (string, error) { return root, nil },
	}
	must.NoErr(t, server.ensureRuntimeBaseDirForSession(ctx, sess.ID, rt))
	if !sameServePath(toolMgr.BaseDir(), root) {
		t.Fatalf("serve root BaseDir = %q, want %q", toolMgr.BaseDir(), root)
	}
	persisted, err := store.Get(ctx, sess.ID)
	must.NoErr(t, err)
	if persisted == nil || !sameServePath(persisted.CWD, root) || persisted.WorktreeDir != "" {
		t.Fatalf("persisted root binding = %#v, want CWD %q and no worktree", persisted, root)
	}
}
