package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestToolManagerIsReadPathApprovedDoesNotPromptOrMutatePermissions(t *testing.T) {
	root := t.TempDir()
	allowedPath := filepath.Join(root, "allowed.txt")
	must.NoErr(t, os.WriteFile(allowedPath, []byte("ok"), 0o644))
	outside := filepath.Join(t.TempDir(), "outside.txt")
	must.NoErr(t, os.WriteFile(outside, []byte("no"), 0o644))

	permissions := NewToolPermissions()
	must.NoErr(t, permissions.AddReadDir(root))
	beforeRead, beforeWrite, beforeShell := permissions.Snapshot()
	approval := NewApprovalManager(permissions)
	prompted := false
	approval.PromptUIFunc = func(string, bool, bool, string) (ApprovalResult, error) {
		prompted = true
		return ApprovalResult{}, nil
	}
	manager := &ToolManager{ApprovalMgr: approval}

	if !manager.IsReadPathApproved(allowedPath) {
		t.Fatal("pre-approved path was denied")
	}
	if manager.IsReadPathApproved(outside) {
		t.Fatal("unapproved path was allowed")
	}
	afterRead, afterWrite, afterShell := permissions.Snapshot()
	if prompted || !reflect.DeepEqual(beforeRead, afterRead) || !reflect.DeepEqual(beforeWrite, afterWrite) || !reflect.DeepEqual(beforeShell, afterShell) {
		t.Fatalf("non-interactive check prompted=%v or mutated permissions: before=%v/%v/%v after=%v/%v/%v", prompted, beforeRead, beforeWrite, beforeShell, afterRead, afterWrite, afterShell)
	}
}
