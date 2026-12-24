package memory

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/term-llm/term-llm/internal/atomicfile"
)

// canonicalRecentPath resolves every alias of a file to one path, so they share
// a lock and state and a symlink is never replaced. The file may not exist yet.
func canonicalRecentPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if real, err := filepath.EvalSymlinks(path); err == nil || !os.IsNotExist(err) {
		return real, err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path, nil
	}
	if parent, err = canonicalRecentPath(parent); err != nil {
		return "", err
	}
	path = filepath.Join(parent, filepath.Base(path))
	if target, err := os.Readlink(path); err == nil { // a link to a missing file
		if !filepath.IsAbs(target) {
			target = filepath.Join(parent, target)
		}
		return canonicalRecentPath(target)
	}
	return path, nil
}

func readRecentFile(path string) (recentFile, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return recentFile{}, nil
	}
	if err != nil {
		return recentFile{}, fmt.Errorf("read current recent.md: %w", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		return recentFile{}, fmt.Errorf("stat current recent.md: %w", err)
	}
	return recentFile{Content: string(data), Exists: true, ModTime: info.ModTime()}, nil
}

// backupRecentFile keeps a private copy without ever overwriting an earlier one.
// It reuses only a private regular file: a link may lead back to recent.md.
func backupRecentFile(path, content string, now time.Time) error {
	for _, name := range []string{path + ".bak", path + now.Format(".20060102T150405.000000000Z") + ".bak"} {
		if info, err := os.Lstat(name); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o077 == 0 {
			if existing, err := os.ReadFile(name); err == nil && string(existing) == content {
				return nil
			}
		}
		f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		if err != nil {
			return err
		}
		_, err = f.WriteString(content)
		if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
			_ = os.Remove(name)
			return err
		}
		return atomicfile.SyncDir(filepath.Dir(name))
	}
	return errors.New("no free backup name")
}

func withLockedRecentFile(recentPath string, fn func() error) (err error) {
	if err := os.MkdirAll(filepath.Dir(recentPath), 0o755); err != nil {
		return fmt.Errorf("create memory directory: %w", err)
	}

	unlock, err := lockRecentFile(recentPath + ".lock")
	if err != nil {
		return fmt.Errorf("lock recent.md: %w", err)
	}
	defer func() {
		if unlockErr := unlock(); err == nil && unlockErr != nil {
			err = unlockErr
		}
	}()

	return fn()
}

// writeRecentFileAtomically replaces the file durably, keeping its permissions;
// a new file is private. verify runs last before the rename and may veto it.
func writeRecentFileAtomically(recentPath, content string, verify func() error) error {
	perm := os.FileMode(0o600)
	if info, err := os.Stat(recentPath); err == nil {
		perm = info.Mode().Perm()
	} else if !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("stat recent.md: %w", err)
	}
	dir := filepath.Dir(recentPath)
	base := filepath.Base(recentPath)
	tf, err := os.CreateTemp(dir, "."+base+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tempPath := tf.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tempPath)
		}
	}()

	if _, err := tf.WriteString(content); err != nil {
		_ = tf.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tf.Sync(); err != nil {
		_ = tf.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tf.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Chmod(tempPath, perm); err != nil {
		return fmt.Errorf("set temp file permissions: %w", err)
	}
	if err := verify(); err != nil {
		return err
	}
	if err := atomicfile.Replace(tempPath, recentPath); err != nil {
		return fmt.Errorf("replace recent.md: %w", err)
	}

	cleanup = false
	return nil
}
