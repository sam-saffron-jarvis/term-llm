package ask

import (
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

var (
	askTestDBTemplateOnce sync.Once
	askTestDBTemplateData []byte
	askTestDBTemplateErr  error
)

// seedAskSessionDB writes a clean, already-migrated empty SQLite session
// database to dst so repeated ask tests avoid re-running all schema migrations.
func seedAskSessionDB(t *testing.T, dst string) string {
	t.Helper()
	askTestDBTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "term-llm-ask-db-template-*")
		if err != nil {
			askTestDBTemplateErr = err
			return
		}
		defer os.RemoveAll(dir)
		src := filepath.Join(dir, "sessions.db")
		store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: src})
		if err != nil {
			askTestDBTemplateErr = err
			return
		}
		if err := store.Close(); err != nil {
			askTestDBTemplateErr = err
			return
		}
		askTestDBTemplateData, askTestDBTemplateErr = os.ReadFile(src)
	})
	must.NoErr(t, askTestDBTemplateErr, "build session DB template")
	if err := os.WriteFile(dst, askTestDBTemplateData, 0o600); err != nil {
		t.Fatalf("seed session DB %s: %v", dst, err)
	}
	return dst
}
