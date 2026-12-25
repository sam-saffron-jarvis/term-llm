package tools

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRootReadGrant(t *testing.T) {
	p := NewToolPermissions()
	must.NoErr(t, p.AddReadDir(string(filepath.Separator)))
	target := filepath.Join(string(filepath.Separator), "etc", "hosts")
	if !p.isPathInDirs(target, p.ReadDirs) {
		t.Fatalf("root did not contain %s", target)
	}
	base := t.TempDir()
	sibling := base + "-other"
	must.NoErr(t, p.AddReadDir(base))
	if p.isPathInDirs(sibling, []string{base}) {
		t.Fatal("sibling escaped normal root")
	}
}
func TestWorkspaceNoneRebind(t *testing.T) {
	first := t.TempDir()
	second := t.TempDir()
	cfg := DefaultToolConfig()
	cfg.Enabled = []string{ReadFileToolName}
	cfg.BaseDir = first
	cfg.ShellWorkingDir = first
	cfg.Workspace = "none"
	r, err := NewLocalToolRegistry(&cfg, nil, nil)
	must.NoErr(t, err)
	must.NoErr(t, r.SetBaseDirWithContext(context.Background(), second))
	if got := r.BaseDir(); got != second {
		t.Fatalf("base=%q", got)
	}
	if r.approval.root().primaryWorkspace != "" {
		t.Fatal("workspace proposal created")
	}
}
func TestWorkspaceNoneChild(t *testing.T) {
	root := NewApprovalManager(NewToolPermissions())
	workspace := t.TempDir()
	must.NoErr(t, root.SetPrimaryWorkspace(workspace))
	child := NewApprovalManager(NewToolPermissions())
	child.WorkspacePolicy = "none"
	must.NoErr(t, child.SetParent(root))
	called := false
	root.WorkspacePromptFunc = func(string) (WorkspaceApprovalResult, error) { called = true; return WorkspaceApprovalResult{}, nil }
	must.NoErr(t, child.EnsurePrimaryWorkspaceAccess(context.Background()))
	if called {
		t.Fatal("inherited workspace prompted")
	}
	if root.primaryWorkspace != workspace {
		t.Fatal("parent proposal mutated")
	}
}
func TestWorkspaceNoneToolSpecs(t *testing.T) {
	m := NewApprovalManager(NewToolPermissions())
	m.WorkspacePolicy = "none"
	specs := []core.ToolSpec{{Name: ManageWorkspaceToolName}, {Name: ReadFileToolName}}
	got := FilterToolSpecsForApprovalMode(specs, m)
	if len(got) != 1 || got[0].Name != ReadFileToolName {
		t.Fatalf("specs=%v", got)
	}
}
