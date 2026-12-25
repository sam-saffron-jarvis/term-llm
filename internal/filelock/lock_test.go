package filelock

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestTryLockDoesNotWaitForHeldLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resource.lock")
	unlock, err := TryLock(path)
	must.NoErr(t, err, "first TryLock")
	if _, err := TryLock(path); !errors.Is(err, ErrContended) {
		t.Fatalf("second TryLock: got %v, want ErrContended", err)
	}
	must.NoErr(t, unlock(), "unlock")
	unlockAgain, err := TryLock(path)
	must.NoErr(t, err, "TryLock after release")
	must.NoErr(t, unlockAgain(), "second unlock")
}

func TestLockReleaseAndReacquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "resource.lock")
	unlock, err := Lock(path)
	must.NoErr(t, err, "first Lock")
	if info, err := os.Stat(path); err != nil {
		t.Fatalf("stat lock file: %v", err)
	} else if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		t.Fatalf("lock file permissions = %o, want no group/other access", info.Mode().Perm())
	}
	must.NoErr(t, unlock(), "first unlock")
	unlockAgain, err := Lock(path)
	must.NoErr(t, err, "reacquire after release")
	must.NoErr(t, unlockAgain(), "second unlock")
	if err := unlock(); err == nil {
		t.Fatal("double unlock unexpectedly succeeded")
	}
}

func TestTryLockDistinguishesOpenFailure(t *testing.T) {
	_, err := TryLock(filepath.Join(t.TempDir(), "missing", "resource.lock"))
	if !errors.Is(err, os.ErrNotExist) || errors.Is(err, ErrContended) {
		t.Fatalf("open failure: got %v, want os.ErrNotExist without ErrContended", err)
	}
}
