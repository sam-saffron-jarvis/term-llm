//go:build unix

package skills

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/term-llm/term-llm/internal/filebundle"
)

func TestSkillFilesCatalogMatchesConfinedLookup(t *testing.T) {
	r, root, home := filesTestRegistry(t)
	lower := filepath.Join(home, ".skills")
	for _, name := range []string{"linked", "pipe", "plain", "notes"} {
		writeSkill(t, filepath.Join(lower, name), manifest(name, ""))
	}
	outside := filepath.Join(home, "outside.md")
	if err := os.WriteFile(outside, []byte(manifest("linked", "")), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"linked", "pipe", "plain"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(outside, filepath.Join(root, "linked", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe", "SKILL.md"), 0o644); err != nil {
		t.Skipf("named pipes unavailable: %v", err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "notes")); err != nil {
		t.Fatal(err)
	}
	huge := manifest("huge", "") + strings.Repeat("x", maxManifestBytes)
	writeSkill(t, filepath.Join(root, "huge"), huge)

	catalog := catalogByName(r)
	for name, want := range map[string]string{"linked": "symbolic link", "pipe": "not a regular file", "huge": "larger than"} {
		if entry := catalog[name]; !entry.Editable || !strings.Contains(entry.Error, want) || strings.Contains(entry.Error, home) {
			t.Fatalf("%s = %+v, want a root-relative %q error from the higher copy", name, entry, want)
		}
		if _, err := r.SkillFileTree(name); name != "huge" && !errors.Is(err, filebundle.ErrInvalid) {
			t.Fatalf("%s opened a lower copy: %v", name, err)
		}
	}
	// A directory without a manifest, or a link to a file, isn't a skill, so
	// the lower copy stays addressable just as in discovery.
	if entry := catalog["plain"]; entry.Editable || entry.Error != "" {
		t.Fatalf("plain = %+v", entry)
	}
	if entry := catalog["notes"]; entry.Editable || entry.Error != "" {
		t.Fatalf("notes = %+v", entry)
	}
	if len(catalog) != 5 {
		t.Fatalf("catalog = %+v", catalog)
	}

	// An oversized manifest remains readable and repairable.
	file, err := r.ReadSkillFile("huge", "SKILL.md")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.UpdateSkillFiles("huge", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("huge", ""))}, map[string]*string{"SKILL.md": &file.Revision}); err != nil {
		t.Fatal(err)
	}
	if entry := catalogByName(r)["huge"]; entry.Error != "" {
		t.Fatalf("repaired = %+v", entry)
	}
}
