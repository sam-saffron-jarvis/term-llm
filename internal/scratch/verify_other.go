//go:build !unix

package scratch

import (
	"os"
	"path/filepath"
	"strings"
)

// Supported reports whether the host OS supports verified private session scratch directories.
func Supported() bool { return false }

func userRootName() string {
	return "term-llm-scratch"
}

func verifyDirOwnershipAndMode(string, os.FileInfo) error {
	return ErrUnsupportedPlatform
}

func verifyFileOwnership(string, os.FileInfo) error {
	return ErrUnsupportedPlatform
}

func tryLockFile(*os.File) (bool, error) {
	return false, ErrUnsupportedPlatform
}

func unlockFile(*os.File) {}

func isEnvKey(entry, key string) bool {
	return len(entry) > len(key) && strings.EqualFold(entry[:len(key)], key) && entry[len(key)] == '='
}

func resolveTempBase() string {
	tmp := os.TempDir()
	if resolved, err := filepath.EvalSymlinks(tmp); err == nil && resolved != "" {
		return resolved
	}
	return filepath.Clean(tmp)
}
