package debugheaders

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNameStorePersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "patterns")
	for _, want := range [][]string{{"employee", "^x-b$"}, {}, DefaultNamePatterns()} {
		must.NoErr(t, OpenNames(path).Save(want))
		if got := OpenNames(path).Settings().HiddenHeaders; got == nil || !slices.Equal(got, want) {
			t.Errorf("reopened = %#v; want %v", got, want)
		}
	}
	// Saving the defaults drops the override so later default changes apply.
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("defaults kept an override: %v", err)
	}
}

func TestNameStoreHidesEverythingWhenUnusable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "patterns")
	must.NoErr(t, os.WriteFile(path, []byte("auth("), 0o600))
	if s := OpenNames(path); !s.Active().Hides("Accept") || !slices.Equal(s.Settings().HiddenHeaders, []string{"."}) {
		t.Errorf("unusable file exposes values: %v", s.Settings())
	}
}

func TestNameStoreKeepsPatternsOnFailure(t *testing.T) {
	s := OpenNames(filepath.Join(t.TempDir(), "missing", "patterns"))
	if err := s.Save([]string{"employee"}); !errors.Is(err, ErrNotSaved) {
		t.Errorf("storage error = %v", err)
	}
	if err := s.Save([]string{"auth("}); err == nil || errors.Is(err, ErrNotSaved) {
		t.Errorf("validation error = %v", err)
	}
	if !slices.Equal(s.Settings().HiddenHeaders, DefaultNamePatterns()) {
		t.Errorf("failed save changed patterns: %v", s.Settings())
	}
}
