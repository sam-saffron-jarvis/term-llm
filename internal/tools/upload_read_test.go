package tools

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestExplicitReadFileGrant(t *testing.T) {
	dir := t.TempDir()
	uploaded := filepath.Join(dir, "upload.bin")
	sibling := filepath.Join(dir, "other.bin")
	for _, path := range []string{uploaded, sibling} {
		must.NoErr(t, os.WriteFile(path, []byte("data"), 0600))
	}
	parent := NewApprovalManager(NewToolPermissions())
	must.NoErr(t, parent.AddReadFile(uploaded))
	if err := parent.AddReadFile(dir); err == nil {
		t.Fatal("granted a directory")
	}
	child := NewApprovalManager(NewToolPermissions())
	must.NoErr(t, child.SetParent(parent))
	for _, mgr := range []*ApprovalManager{parent, child, NewApprovalManager(NewToolPermissions())} {
		for _, tc := range []struct {
			path        string
			write, want bool
		}{
			{uploaded, false, mgr == parent || mgr == child},
			{uploaded, true, false}, {sibling, false, false}, {dir, false, false},
		} {
			_, allowed, err := mgr.checkPathApprovalNoPrompt("read_file", tc.path, tc.path, tc.write)
			if err != nil || allowed != tc.want {
				t.Fatalf("path=%s write=%v: allowed=%v err=%v want=%v", tc.path, tc.write, allowed, err, tc.want)
			}
		}
	}
	// Replacing an upload with a symlink must not authorize its new target.
	must.NoErr(t, os.Remove(uploaded))
	if err := os.Symlink(sibling, uploaded); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	if parent.isExplicitReadFile(uploaded) {
		t.Fatal("grant followed a replaced symlink")
	}
}
