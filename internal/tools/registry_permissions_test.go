package tools

import (
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewToolManagerSharesBuiltPermissions(t *testing.T) {
	dir := t.TempDir()
	mgr, err := NewToolManager(&ToolConfig{
		Enabled:  []string{ReadFileToolName},
		ReadDirs: []string{dir},
	}, nil)
	must.NoErr(t, err, "NewToolManager")
	defer mgr.ApprovalMgr.Close()

	if mgr.Registry.permissions != mgr.ApprovalMgr.permissions {
		t.Fatal("registry and approval manager do not share permissions")
	}
	readDirs, _, _ := mgr.Registry.permissions.Snapshot()
	resolvedDir, err := filepath.EvalSymlinks(dir)
	must.NoErr(t, err, "EvalSymlinks")
	if len(readDirs) != 1 || readDirs[0] != filepath.Clean(resolvedDir) {
		t.Fatalf("read dirs = %v, want [%s]", readDirs, filepath.Clean(resolvedDir))
	}
}

func TestNewLocalToolRegistryBuildsPermissionsWithoutManager(t *testing.T) {
	dir := t.TempDir()
	registry, err := NewLocalToolRegistry(&ToolConfig{
		Enabled:  []string{ReadFileToolName},
		ReadDirs: []string{dir},
	}, nil, nil)
	must.NoErr(t, err, "NewLocalToolRegistry")
	defer registry.approval.Close()

	if registry.permissions != registry.approval.permissions {
		t.Fatal("registry and generated approval manager do not share permissions")
	}
	allowed, err := registry.permissions.IsPathAllowedForRead(dir)
	must.NoErr(t, err, "IsPathAllowedForRead")
	if !allowed {
		t.Fatalf("generated permissions do not allow configured read dir %s", dir)
	}
}

func TestNewLocalToolRegistryReusesManagerPermissions(t *testing.T) {
	managerDir := t.TempDir()
	configDir := t.TempDir()
	perms := NewToolPermissions()
	must.NoErr(t, perms.AddReadDir(managerDir), "AddReadDir")
	approvalMgr := NewApprovalManager(perms)
	defer approvalMgr.Close()

	registry, err := NewLocalToolRegistry(&ToolConfig{
		Enabled:    []string{ReadFileToolName},
		ReadDirs:   []string{configDir},
		ShellAllow: []string{"echo ["}, // Rebuilding these permissions would fail.
	}, nil, approvalMgr)
	must.NoErr(t, err, "NewLocalToolRegistry")
	if registry.permissions != perms {
		t.Fatal("registry did not reuse the approval manager permissions")
	}
	allowed, err := registry.permissions.IsPathAllowedForRead(configDir)
	must.NoErr(t, err, "IsPathAllowedForRead")
	if allowed {
		t.Fatalf("registry rebuilt permissions from config instead of reusing manager permissions")
	}
}
