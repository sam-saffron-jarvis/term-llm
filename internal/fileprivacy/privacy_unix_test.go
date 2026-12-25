//go:build !windows

package fileprivacy

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPrivateModesAndChecks(t *testing.T) {
	for _, mode := range []os.FileMode{0o400, 0o600} {
		info := fakeInfo{mode: mode}
		if err := CheckFile(info); err != nil {
			t.Fatalf("CheckFile(%04o): %v", mode, err)
		}
	}
	for _, mode := range []os.FileMode{0o640, 0o604, 0o644} {
		if err := CheckFile(fakeInfo{mode: mode}); err == nil {
			t.Fatalf("CheckFile(%04o) unexpectedly passed", mode)
		}
	}
	must.NoErr(t, CheckDir(fakeInfo{mode: 0o700}), "CheckDir(0700)")
	if err := CheckDir(fakeInfo{mode: 0o755}); err == nil {
		t.Fatal("CheckDir(0755) unexpectedly passed")
	}
}

func TestWriteFileAtomicUsesPrivateModeAndDurabilityHelper(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret.json")
	must.NoErr(t, WriteFileAtomic(path, []byte("secret")), "WriteFileAtomic")
	info, err := os.Stat(path)
	must.NoErr(t, err)
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("mode = %04o, want 0600", perm)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "secret" {
		t.Fatalf("content = %q, err=%v", got, err)
	}
}

type fakeInfo struct{ mode os.FileMode }

func (f fakeInfo) Name() string       { return "fake" }
func (f fakeInfo) Size() int64        { return 0 }
func (f fakeInfo) Mode() os.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return time.Time{} }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }

func TestWriteFileAtomicFailureLeavesExistingFileUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permission failure is not reliable as root")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	must.NoErr(t, os.WriteFile(path, []byte("old"), 0o600))
	must.NoErr(t, os.Chmod(dir, 0o500))
	defer func() { _ = os.Chmod(dir, 0o700) }()
	if err := WriteFileAtomic(path, []byte("new")); err == nil {
		t.Fatal("WriteFileAtomic succeeded in a read-only directory")
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "old" {
		t.Fatalf("content changed after failed write: %q, err=%v", got, err)
	}
}
