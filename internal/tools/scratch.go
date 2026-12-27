package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/pathutil"
	"github.com/term-llm/term-llm/internal/scratch"
)

// SetScratchScope binds or clears this manager's non-inherited session scratch scope.
func (m *ToolManager) SetScratchScope(scope *scratch.Scope) {
	if m == nil {
		return
	}
	if m.Registry != nil {
		m.Registry.SetScratchScope(scope)
	}
	if m.ApprovalMgr != nil {
		m.ApprovalMgr.SetScratchScope(scope)
	}
}

// SetScratchScope binds or clears this registry's non-inherited session scratch scope.
func (r *LocalToolRegistry) SetScratchScope(scope *scratch.Scope) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.scratchScope = scope
	approval := r.approval
	r.mu.Unlock()
	if approval != nil {
		approval.SetScratchScope(scope)
	}
}

// SetScratchScope binds or clears the session-local scratch exception on this
// ApprovalManager only. It is never a workspace grant and is never inherited by
// child agents or forks.
func (m *ApprovalManager) SetScratchScope(scope *scratch.Scope) {
	if m == nil {
		return
	}
	m.toolAllowMu.Lock()
	m.scratchScope = scope
	m.toolAllowMu.Unlock()
}

// ScratchScope returns this manager's own session scratch scope without walking parents.
func (m *ApprovalManager) ScratchScope() *scratch.Scope {
	if m == nil {
		return nil
	}
	m.toolAllowMu.RLock()
	scope := m.scratchScope
	m.toolAllowMu.RUnlock()
	return scope
}

// scratchFileAllowed grants no-extra-prompt access only to admitted read_file,
// grep, and write_file operations inside this session's verified scratch directory.
// It never walks m.parent and never acts as a workspace grant.
func (m *ApprovalManager) scratchFileAllowed(toolName, absPath string, isWrite bool) bool {
	if m == nil {
		return false
	}
	if isWrite && toolName != WriteFileToolName {
		return false
	}
	if !isWrite && toolName != ReadFileToolName && toolName != GrepToolName {
		return false
	}
	scope := m.ScratchScope()
	if scope == nil {
		return false
	}
	inScratch, _, err := scope.ClassifyDirectPath(absPath, absPath, isWrite)
	return inScratch && err == nil
}

// LocalShellAvailable reports whether direct local shell execution is available
// for this call (false when routed through a shared/collaborative shell).
func (t *ShellTool) LocalShellAvailable(ctx context.Context) bool {
	if t == nil {
		return false
	}
	controller, routing := t.collaborativeShell()
	binding, hasBinding := CollaborativeShellRunBindingFromContext(ctx)
	if routing == ShellRoutingControllerRequired && (controller == nil || !hasBinding) {
		return false
	}
	return !(hasBinding && binding.Required)
}

func rawAbsForScratchCheck(path string, cfg *ToolConfig) string {
	expanded, err := pathutil.Expand(path)
	if err != nil || strings.TrimSpace(expanded) == "" {
		return ""
	}
	if !filepath.IsAbs(expanded) && cfg != nil {
		if base := strings.TrimSpace(cfg.WorkingDir()); base != "" {
			expanded = filepath.Join(base, expanded)
		}
	}
	if abs, err := filepath.Abs(expanded); err == nil {
		return abs
	}
	return filepath.Clean(expanded)
}

func scratchErrorToToolError(displayPath string, err error) *ToolError {
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return NewToolError(ErrFileNotFound, displayPath)
	}
	if errors.Is(err, scratch.ErrReadOnlyAuto) {
		return NewToolErrorf(ErrPermissionDenied, "%v", err)
	}
	return NewToolErrorf(ErrInvalidParams, "%s: %v", displayPath, err)
}

func resolveScratchPath(approval *ApprovalManager, cfg *ToolConfig, requested string, isWrite bool) (string, scratch.ResolvedFile, bool, error) {
	scope := approval.ScratchScope()
	if scratch.IsRef(requested) {
		if scope == nil {
			if _, err := scratch.ParseRef(requested); err != nil {
				return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, err)
			}
			if !scratch.Supported() {
				return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, scratch.ErrUnsupportedPlatform)
			}
			return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, scratch.ErrUnavailable)
		}
		rf, err := scope.ResolveRef(requested, isWrite)
		if err != nil {
			return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, err)
		}
		return rf.AbsPath, rf, true, nil
	}

	rawAbs := rawAbsForScratchCheck(requested, cfg)
	if scope != nil && rawAbs != "" {
		if info, err := os.Lstat(rawAbs); err == nil && info.Mode()&os.ModeSymlink != 0 {
			if inScratch, _, cerr := scope.ClassifyDirectPath(rawAbs, rawAbs, isWrite); inScratch {
				return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, cerr)
			}
		}
	}

	resolved, err := resolveToolPathWithConfig(requested, isWrite, cfg)
	if err != nil {
		return "", scratch.ResolvedFile{}, false, err
	}
	if scope != nil {
		inScratch, rf, cerr := scope.ClassifyDirectPath(rawAbs, resolved, isWrite)
		if inScratch {
			if cerr != nil {
				return "", scratch.ResolvedFile{}, true, scratchErrorToToolError(requested, cerr)
			}
			return rf.AbsPath, rf, true, nil
		}
	}
	return resolved, scratch.ResolvedFile{}, false, nil
}

func (t *GrepTool) prepareGrepTarget(ctx context.Context, searchPath, pattern, intent, warning string) (resolvedPath, effectiveIntent, displayBase string, errOut *core.ToolOutput) {
	resolved, _, isScratch, err := resolveScratchPath(t.approval, t.config, searchPath, false)
	if err != nil {
		var out core.ToolOutput
		if toolErr, ok := err.(*ToolError); ok {
			out = toolErrorOutput(warning, toolErr)
		} else {
			out = toolErrorOutput(warning, NewToolErrorf(ErrExecutionFailed, "cannot resolve path: %v", err))
		}
		return "", "", "", &out
	}
	if t.approval != nil {
		outcome, err := t.approval.CheckPathApprovalWithContext(ctx, GrepToolName, resolved, pattern, false)
		if err != nil {
			out := pathApprovalErrorOutput(warning, err)
			return "", "", "", &out
		}
		if outcome == Cancel {
			out := pathApprovalErrorOutput(warning, NewToolErrorf(ErrPermissionDenied, "access denied: %s", searchPath))
			return "", "", "", &out
		}
	}
	if isScratch {
		return resolved, "", "", nil
	}
	return resolved, intent, t.grepDisplayBase(), nil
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

func pathWithinDirPath(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	cleanPath, cleanDir := filepath.Clean(path), filepath.Clean(dir)
	if cleanPath == cleanDir {
		return true
	}
	sep := string(filepath.Separator)
	if !strings.HasSuffix(cleanDir, sep) {
		cleanDir += sep
	}
	return strings.HasPrefix(cleanPath, cleanDir)
}

func isOwnScratchPath(scope *scratch.Scope, path string) bool {
	if scope == nil || path == "" {
		return false
	}
	if scope.ContainsPath(path) {
		return true
	}
	canon, canonErr := canonicalizePath(path)
	if canonErr == nil && scope.ContainsPath(canon) {
		return true
	}
	if canonScope, err := canonicalizePath(scope.Dir()); err == nil && canonScope != "" {
		if pathWithinDirPath(path, canonScope) || (canonErr == nil && pathWithinDirPath(canon, canonScope)) {
			return true
		}
	}
	return false
}

func filterScratchOutputClaims(scope *scratch.Scope, claims []normalizedOutputClaim) []normalizedOutputClaim {
	if scope == nil || len(claims) == 0 {
		return append([]normalizedOutputClaim(nil), claims...)
	}
	kept := make([]normalizedOutputClaim, 0, len(claims))
	for _, claim := range claims {
		if claim.literal && isOwnScratchPath(scope, claim.pattern) {
			continue
		}
		kept = append(kept, claim)
	}
	return kept
}

func firstScratchScope(scopes []*scratch.Scope) *scratch.Scope {
	for _, s := range scopes {
		if s != nil {
			return s
		}
	}
	return nil
}

func filterOwnScratchSources(scope *scratch.Scope, sources map[string]shellCandidateSource) []string {
	paths := make([]string, 0, len(sources))
	for path := range sources {
		if isOwnScratchPath(scope, path) {
			delete(sources, path)
			continue
		}
		paths = append(paths, path)
	}
	return paths
}

func excludeOwnScratchCandidates(scope *scratch.Scope, candidates map[string]*shellPostCandidate, paths []string) []string {
	if scope == nil || len(paths) == 0 {
		return paths
	}
	kept := make([]string, 0, len(paths))
	for _, path := range paths {
		if isOwnScratchPath(scope, path) {
			delete(candidates, path)
			continue
		}
		kept = append(kept, path)
	}
	return kept
}

func prepareLocalShellScratch(ctx context.Context, approval *ApprovalManager, env []string, previewLimit int64) (nextEnv []string, scope *scratch.Scope, capture *scratch.ShellCapture, policy core.AutoSpillPolicy) {
	scope = approval.ScratchScope()
	scratchDir := ""
	if scope != nil {
		if dir, err := scope.EnsureDir(); err == nil {
			scratchDir = dir
		}
	}
	nextEnv = scratch.WithEnvVar(env, scratchDir)
	var ok bool
	policy, ok = core.AutoSpillPolicyFromContext(ctx)
	if ok && policy.Recovery != core.SpillRecoveryNone && scope != nil {
		capture = scope.NewShellCapture(previewLimit)
	}
	return nextEnv, scope, capture, policy
}

func shellCancelSpillNotice(capture *scratch.ShellCapture, policy core.AutoSpillPolicy, formatted string, timedOut bool) string {
	if capture == nil {
		return ""
	}
	shellCut := capture.StdoutTruncated() || capture.StderrTruncated()
	engineCut := policy.PreviewLimit > 0 && utf8.RuneCountInString(formatted) > policy.PreviewLimit
	capture.Discard()
	if !shellCut && !engineCut {
		return ""
	}
	if timedOut {
		return scratch.FormatNotSavedNotice("command timed out")
	}
	return scratch.FormatNotSavedNotice("command canceled")
}

func shellPublishSpillNotice(ctx context.Context, capture *scratch.ShellCapture, policy core.AutoSpillPolicy, formatted string) string {
	if capture == nil {
		return ""
	}
	engineCut := policy.PreviewLimit > 0 && utf8.RuneCountInString(formatted) > policy.PreviewLimit
	return capture.Publish(ctx, toScratchRecovery(policy.Recovery), engineCut)
}
