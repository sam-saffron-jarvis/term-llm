package extensions

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSettingsValidationAndComments(t *testing.T) {
	for _, data := range []string{"", "unknown: []", "enabled: [bad/id]", "enabled: [one, one]", "enabled: []\n---\nenabled: []"} {
		if _, err := ParseSettings([]byte(data)); err == nil {
			t.Fatalf("accepted %q", data)
		}
	}
	b, err := SettingsBytes([]byte("# my themes\nenabled: [one] # order\n"), nil)
	must.NoErr(t, err)
	if !strings.Contains(string(b), "# my themes") || !strings.Contains(string(b), "# order") {
		t.Fatalf("lost comments: %s", b)
	}
	s, err := ParseSettings(b)
	if err != nil || len(s.Enabled) != 0 {
		t.Fatalf("empty list: %+v %v", s, err)
	}
	dir := t.TempDir()
	must.NoErr(t, WriteSettings(dir, b))
	got, exists, err := ReadSettings(dir)
	if err != nil || !exists || string(got) != string(b) {
		t.Fatal("settings roundtrip failed")
	}
}
func TestSettingsCannotFollowMainConfigSymlink(t *testing.T) {
	dir := t.TempDir()
	main := filepath.Join(t.TempDir(), "config.yaml")
	original := []byte("sensitive: unchanged\n")
	must.NoErr(t, os.WriteFile(main, original, 0600))
	must.NoErr(t, os.Symlink(main, filepath.Join(dir, SettingsFile)))
	if _, _, err := ReadSettings(dir); err == nil {
		t.Fatal("read followed symlink")
	}
	if err := WriteSettings(dir, []byte("enabled: []")); err == nil {
		t.Fatal("write followed symlink")
	}
	got, _ := os.ReadFile(main)
	if string(got) != string(original) {
		t.Fatal("main config changed")
	}
}
