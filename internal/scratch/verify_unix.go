//go:build unix

package scratch

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// Supported reports whether the host OS supports verified private session scratch directories.
func Supported() bool { return true }

func userRootName() string {
	return fmt.Sprintf("term-llm-%d", os.Getuid())
}

func verifyDirOwnershipAndMode(path string, info os.FileInfo) error {
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("scratch directory must not be a symlink: %s", path)
	}
	if !info.IsDir() {
		return fmt.Errorf("scratch path is not a directory: %s", path)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify scratch directory ownership: %s", path)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("scratch directory is not owned by current user: %s", path)
	}
	perm := info.Mode().Perm()
	if perm&0o077 != 0 {
		return fmt.Errorf("scratch directory has unsafe permissions %04o: %s", perm, path)
	}
	if perm&0o700 != 0o700 {
		return fmt.Errorf("scratch directory is not accessible to owner (%04o): %s", perm, path)
	}
	return nil
}

func verifyFileOwnership(path string, info os.FileInfo) error {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot verify scratch file ownership: %s", path)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("scratch file is not owned by current user: %s", path)
	}
	return nil
}

func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if err == nil {
		return true, nil
	}
	if err == syscall.EWOULDBLOCK || err == syscall.EAGAIN {
		return false, nil
	}
	return false, err
}

func unlockFile(f *os.File) {
	if f != nil {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	}
}

func isEnvKey(entry, key string) bool {
	return len(entry) > len(key) && entry[:len(key)] == key && entry[len(key)] == '='
}

func resolveTempBase() string {
	tmp := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil && resolved != "" {
		return resolved
	}
	return filepath.Clean(tmp)
}
