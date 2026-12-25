package peerbroker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestReadSecretFileAcceptsPrivateFileAfterOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secret")
	secret := strings.Repeat("s", MinCredentialLen)
	must.NoErr(t, os.WriteFile(path, []byte(secret), 0o600))
	got, err := ReadSecretFile(path)
	must.NoErr(t, err, "ReadSecretFile")
	if got != secret {
		t.Fatalf("secret = %q", got)
	}
}
