package sessiontest

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestStoresCloseWithTheirTest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.db")
	for name, open := range map[string]func(testing.TB) *session.SQLiteStore{
		"new":    New,
		"memory": func(t testing.TB) *session.SQLiteStore { return Open(t, ":memory:") },
		"path":   func(t testing.TB) *session.SQLiteStore { return Open(t, path) },
	} {
		var store *session.SQLiteStore
		t.Run(name, func(t *testing.T) {
			store = open(t)
			must.NoErr(t, store.Create(t.Context(), &session.Session{ID: "kept", Provider: "test", Model: "model"}))
		})
		if _, err := store.List(t.Context(), session.ListOptions{}); err == nil {
			t.Errorf("%s: the store is still open after its test", name)
		}
	}
	if sess, err := Open(t, path).Get(t.Context(), "kept"); err != nil || sess == nil {
		t.Fatalf("session after reopening = %v, %v", sess, err)
	}
}

// recorder stands in for a test and keeps what stopped it.
type recorder struct {
	testing.TB
	failed string
}

func (r *recorder) Helper() {}
func (r *recorder) Fatalf(format string, args ...any) {
	r.failed = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

func TestOpenStopsTheTestOnError(t *testing.T) {
	r, done := &recorder{}, make(chan struct{})
	go func() {
		defer close(done)
		Open(r, t.TempDir()) // a directory is not a database
	}()
	<-done
	if !strings.Contains(r.failed, "open session store") {
		t.Fatalf("failure = %q", r.failed)
	}
}
