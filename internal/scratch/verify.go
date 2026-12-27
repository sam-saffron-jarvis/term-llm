package scratch

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	// EnvVar is the environment variable exposed to eligible local shells.
	EnvVar = "TERM_LLM_SCRATCH"

	// AutoDirName is the harness-managed subdirectory inside each session scratch dir.
	AutoDirName = "auto"

	// MaxCombinedBytes is the hard combined byte cap for one automatic result.
	MaxCombinedBytes int64 = 128 * 1024 * 1024 // 128 MiB

	// DefaultSweepTargetBytes is the per-user cleanup target for completed auto files.
	DefaultSweepTargetBytes int64 = 512 * 1024 * 1024 // 512 MiB

	// DefaultMaxAge is the retention window for auto files and idle session dirs.
	DefaultMaxAge = 30 * 24 * time.Hour

	// DefaultGraceWindow protects newly published receipts from immediate eviction.
	DefaultGraceWindow = 5 * time.Minute

	stagingPrefix    = ".stage-"
	sessionDirHexLen = 32
)

// ErrUnsupportedPlatform is returned when the host OS lacks the ownership and
// locking primitives required to verify private session scratch directories.
var ErrUnsupportedPlatform = errors.New("session scratch is unsupported on this platform")

// DefaultUserRoot returns the private per-user temporary root under os.TempDir.
func DefaultUserRoot() string {
	return filepath.Join(resolveTempBase(), userRootName())
}

// SessionDirName derives a stable 32-hex-char directory name from store identity and session ID.
func SessionDirName(storeIdentity, sessionID string) string {
	h := sha256.New()
	h.Write([]byte("term-llm-scratch-v1\x00"))
	h.Write([]byte(storeIdentity))
	h.Write([]byte{0})
	h.Write([]byte(sessionID))
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:sessionDirHexLen/2])
}

func isDerivedSessionDirName(name string) bool {
	if len(name) != sessionDirHexLen {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// SessionDirPath returns the session scratch directory path under userRoot.
func SessionDirPath(userRoot, storeIdentity, sessionID string) string {
	if userRoot == "" {
		userRoot = DefaultUserRoot()
	}
	return filepath.Join(userRoot, SessionDirName(storeIdentity, sessionID))
}

// VerifyExistingDir verifies that path, if it exists, is an owned private non-symlink directory.
func VerifyExistingDir(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("inspect scratch directory %s: %w", path, err)
	}
	if err := verifyDirOwnershipAndMode(path, info); err != nil {
		return true, err
	}
	return true, nil
}

func ensureOwnedPrivateDir(path string) error {
	exists, err := VerifyExistingDir(path)
	if err != nil {
		return err
	}
	if exists {
		return nil
	}
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return fmt.Errorf("create scratch directory %s: %w", path, err)
	}
	exists, err = VerifyExistingDir(path)
	if err != nil {
		return err
	}
	if !exists {
		return fmt.Errorf("scratch directory disappeared during creation: %s", path)
	}
	return nil
}

func verifyRegularNonSymlinkFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("scratch target must not be a symlink: %s", path)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("scratch target must be a regular file: %s", path)
	}
	if err := verifyFileOwnership(path, info); err != nil {
		return nil, err
	}
	return info, nil
}

// RemoveDirNoFollow removes a verified owned private directory tree.
// Go's os.RemoveAll unlinks symlinks directly without following them.
func RemoveDirNoFollow(dir string) error {
	exists, err := VerifyExistingDir(dir)
	if err != nil || !exists {
		return err
	}
	return os.RemoveAll(dir)
}

// RemoveSessionDir removes one session's verified scratch directory if present.
// It never creates directories, never touches other sessions, and never follows symlinks.
func RemoveSessionDir(userRoot, storeIdentity, sessionID string) error {
	if storeIdentity == "" || sessionID == "" {
		return nil
	}
	if userRoot == "" {
		userRoot = DefaultUserRoot()
	}
	exists, err := VerifyExistingDir(userRoot)
	if err != nil || !exists {
		return err
	}
	return RemoveDirNoFollow(SessionDirPath(userRoot, storeIdentity, sessionID))
}

// StripEnvVar returns a copy of env with any TERM_LLM_SCRATCH entries removed.
func StripEnvVar(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if !isEnvKey(entry, EnvVar) {
			out = append(out, entry)
		}
	}
	return out
}

// WithEnvVar strips any inherited/supplied TERM_LLM_SCRATCH and sets it to dir when non-empty.
func WithEnvVar(env []string, dir string) []string {
	out := StripEnvVar(env)
	if dir != "" {
		out = append(out, EnvVar+"="+dir)
	}
	return out
}
