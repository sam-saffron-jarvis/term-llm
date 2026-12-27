// Package wire binds per-session scratch scopes and startup sweeps across CLI, chat, and serve runtimes.
package wire

import (
	"context"
	"strings"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/scratch"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

// Bind attaches a verified session scratch scope to eng and toolMgr when cfg
// enables spills, store is a writable retained local session store, sessionID
// is non-empty, and provider does not opt out (such as agy-bin). Otherwise it
// clears scratch integration.
func Bind(cfg *config.Config, store session.Store, sessionID string, provider core.Provider, eng *engine.Engine, toolMgr *tools.ToolManager) *scratch.Scope {
	sessionID = strings.TrimSpace(sessionID)
	if !scratch.Supported() || !cfg.SpillEnabled() || sessionID == "" || core.ProviderDisablesSessionScratch(provider) {
		Clear(eng, toolMgr)
		return nil
	}
	storeID, ok := session.ScratchStoreIdentity(store)
	if !ok {
		Clear(eng, toolMgr)
		return nil
	}
	reserve := session.SpillNumberReserver(store)
	if reserve == nil {
		Clear(eng, toolMgr)
		return nil
	}
	scope, err := scratch.NewScope(scratch.ScopeOptions{
		StoreIdentity: storeID,
		SessionID:     sessionID,
		ReserveNumber: func(ctx context.Context) (int64, error) {
			return reserve(ctx, sessionID)
		},
	})
	if err != nil {
		Clear(eng, toolMgr)
		return nil
	}
	if toolMgr != nil {
		toolMgr.SetScratchScope(scope)
	}
	if eng != nil {
		eng.SetSessionScratch(true, func(ctx context.Context, ext, content string, recovery core.SpillRecoveryMode) string {
			return scope.SaveText(ctx, ext, content, toScratchRecovery(recovery))
		})
	}
	return scope
}

// BindRuntime binds scratch when retained is true and clears it otherwise.
func BindRuntime(cfg *config.Config, store session.Store, sessionID string, retained bool, provider core.Provider, eng *engine.Engine, toolMgr *tools.ToolManager) *scratch.Scope {
	if !retained {
		Clear(eng, toolMgr)
		return nil
	}
	return Bind(cfg, store, sessionID, provider, eng, toolMgr)
}

// Clear disables session scratch integration on eng and toolMgr.
func Clear(eng *engine.Engine, toolMgr *tools.ToolManager) {
	if toolMgr != nil {
		toolMgr.SetScratchScope(nil)
	}
	if eng != nil {
		eng.SetSessionScratch(false, nil)
	}
}

// StartupSweep runs a best-effort cleanup pass against an existing per-user
// scratch root on startup when scratch is enabled for a retained local store.
// It never creates directories.
func StartupSweep(cfg *config.Config, store session.Store) {
	if !scratch.Supported() || !cfg.SpillEnabled() {
		return
	}
	if _, ok := session.ScratchStoreIdentity(store); !ok {
		return
	}
	root := scratch.DefaultUserRoot()
	exists, err := scratch.VerifyExistingDir(root)
	if err != nil || !exists {
		return
	}
	_, _ = scratch.Sweep(root, scratch.SweepConfig{})
}

func toScratchRecovery(mode core.SpillRecoveryMode) scratch.RecoveryMode {
	switch mode {
	case core.SpillRecoveryURI:
		return scratch.RecoveryURI
	case core.SpillRecoveryURIAndShell:
		return scratch.RecoveryURIAndShell
	case core.SpillRecoveryShellPath:
		return scratch.RecoveryShellPath
	default:
		return scratch.RecoveryNone
	}
}
