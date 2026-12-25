package ask

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// An ask whose user message was never stored must not reach the model: the
// answer would belong to a turn that is missing when the session is resumed.
func TestAskStopsWhenUserMessageIsNotPersisted(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Chdir(t.TempDir())
	path := seedAskSessionDB(t, filepath.Join(t.TempDir(), "sessions.db"))
	configDir := filepath.Join(home, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0700))
	data := fmt.Sprintf("default_provider: mock\nproviders:\n  mock:\n    model: mock-model\nsessions:\n  enabled: true\n  path: %q\nskills:\n  enabled: false\n", path)
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(data), 0600))

	store, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	must.NoErr(t, store.Close())
	db, err := sql.Open("sqlite", path)
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(db.Exec(`CREATE TRIGGER reject_user_rows BEFORE INSERT ON messages WHEN NEW.role = 'user' BEGIN SELECT RAISE(ABORT,'injected user row failure'); END`)))
	must.NoErr(t, db.Close())

	provider := mockprovider.NewMockProvider("mock").AddTextResponse("an answer for a lost turn")
	var output bytes.Buffer
	deps := testDependencies(&output, &output)
	deps.SessionStore.DBPath = path
	deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
	runErr := Run(context.Background(), []string{"please answer"}, Options{Text: true, Porcelain: true, MaxTurns: 5}, deps)

	if requests := provider.RecordedRequests(); len(requests) != 0 {
		t.Errorf("provider received %d requests for a turn whose user message was not stored", len(requests))
	}
	if runErr == nil {
		t.Errorf("ask reported success although its user message was not stored\n%s", &output)
	}
	store, err = session.NewSQLiteStore(session.Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	defer store.Close()
	listed, err := store.List(context.Background(), session.ListOptions{Limit: 10})
	must.NoErr(t, err)
	for _, sess := range listed {
		if sess.UserTurns != 0 {
			t.Errorf("session %s user turns = %d, want 0 for an unstored user message", sess.ID, sess.UserTurns)
		}
		if sess.Status != session.StatusError {
			t.Errorf("session %s status = %q, want %q after a refused ask", sess.ID, sess.Status, session.StatusError)
		}
	}
}
