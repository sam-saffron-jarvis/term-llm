package engine

import (
	"context"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// SpillTextSaver persists complete text output (such as read_url) into session
// scratch and returns the short saved/not-saved notice.
type SpillTextSaver func(ctx context.Context, ext, content string, recovery core.SpillRecoveryMode) string

// SetSessionScratch enables or disables automatic spill coordination on this
// engine. Providers that disable session scratch (such as agy-bin) always
// remain opted out.
func (e *Engine) SetSessionScratch(enabled bool, saveText SpillTextSaver) {
	if e == nil {
		return
	}
	e.callbackMu.Lock()
	defer e.callbackMu.Unlock()
	if !enabled || core.ProviderDisablesSessionScratch(e.provider) {
		e.sessionScratchEnabled = false
		e.spillTextSaver = nil
		return
	}
	e.sessionScratchEnabled = true
	e.spillTextSaver = saveText
}

// SessionScratchEnabled reports whether this engine has active session scratch
// integration (enabled and not disabled by its provider).
func (e *Engine) SessionScratchEnabled() bool {
	if e == nil {
		return false
	}
	e.callbackMu.RLock()
	enabled := e.sessionScratchEnabled
	e.callbackMu.RUnlock()
	return enabled && !core.ProviderDisablesSessionScratch(e.provider)
}

func (e *Engine) autoSpillPolicyForCall(ctx context.Context, toolName string) (core.AutoSpillPolicy, bool) {
	if nestedExecution(ctx) {
		return core.AutoSpillPolicy{}, false
	}
	if toolName != "shell" && toolName != core.ReadURLToolName {
		return core.AutoSpillPolicy{}, false
	}
	if core.ProviderDisablesSessionScratch(e.provider) {
		return core.AutoSpillPolicy{}, false
	}
	e.callbackMu.RLock()
	enabled := e.sessionScratchEnabled
	saveText := e.spillTextSaver
	e.callbackMu.RUnlock()
	if !enabled {
		return core.AutoSpillPolicy{}, false
	}
	recovery := e.spillRecoveryMode(ctx)
	if recovery == core.SpillRecoveryNone {
		return core.AutoSpillPolicy{}, false
	}
	return core.AutoSpillPolicy{
		PreviewLimit: e.effectiveToolOutputLimit(),
		Recovery:     recovery,
		SaveText:     saveText,
	}, true
}

func (e *Engine) spillRecoveryMode(ctx context.Context) core.SpillRecoveryMode {
	hasURI := e.hasPermittedTool(ctx, "read_file") || e.hasPermittedTool(ctx, "grep")
	hasLocalShell := e.hasPermittedLocalShell(ctx)
	switch {
	case hasURI && hasLocalShell:
		return core.SpillRecoveryURIAndShell
	case hasURI:
		return core.SpillRecoveryURI
	case hasLocalShell:
		return core.SpillRecoveryShellPath
	default:
		return core.SpillRecoveryNone
	}
}

func (e *Engine) hasPermittedLocalShell(ctx context.Context) bool {
	shellTool, ok := e.permittedTool(ctx, "shell")
	if !ok {
		return false
	}
	if checker, ok := shellTool.(interface{ LocalShellAvailable(context.Context) bool }); ok && !checker.LocalShellAvailable(ctx) {
		return false
	}
	return true
}

func (e *Engine) hasPermittedTool(ctx context.Context, name string) bool {
	_, ok := e.permittedTool(ctx, name)
	return ok
}

func (e *Engine) permittedTool(ctx context.Context, name string) (core.Tool, bool) {
	if e == nil || e.tools == nil {
		return nil, false
	}
	tool, ok := e.tools.Get(name)
	if !ok || tool == nil {
		return nil, false
	}
	if !e.toolCallAllowed(ctx, name) {
		return nil, false
	}
	return tool, true
}
