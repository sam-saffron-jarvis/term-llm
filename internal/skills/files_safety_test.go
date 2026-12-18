package skills

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/term-llm/term-llm/internal/filebundle"
)

func writeSkill(t *testing.T, dir, text string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func catalogByName(r *Registry) map[string]CatalogEntry {
	out := map[string]CatalogEntry{}
	for _, entry := range r.FilesCatalog() {
		out[entry.Name] = entry
	}
	return out
}

func TestSkillManifestEntryUsesListedSpelling(t *testing.T) {
	entries := func(names ...string) []fs.DirEntry {
		fsys := fstest.MapFS{}
		for _, name := range names {
			fsys[name] = &fstest.MapFile{}
		}
		list, _ := fs.ReadDir(fsys, ".")
		return list
	}
	for _, tc := range []struct {
		names []string
		want  string
	}{
		{[]string{"skill.md", "a"}, "skill.md"},
		{[]string{"skill.md", "SKILL.md"}, "SKILL.md"},
		{[]string{"Skill.md"}, "Skill.md"},
	} {
		if got, err := manifestEntry(entries(tc.names...)); err != nil || got != tc.want {
			t.Fatalf("%v = %q, %v", tc.names, got, err)
		}
	}
	if _, err := manifestEntry(entries("README.md")); err == nil {
		t.Fatal("missing manifest accepted")
	}
}

func TestSkillDiscoveryIgnoresRemovalTrash(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	writeSkill(t, filepath.Join(root, filebundle.RemovePrefix+"abc"), manifest("ghost", ""))
	if found, err := r.HasAnySkill(); err != nil || found {
		t.Fatalf("HasAnySkill = %v, %v", found, err)
	}
	writeSkill(t, filepath.Join(root, ".legacy"), manifest("legacy", ""))
	list, err := r.List()
	if err != nil || len(list) != 1 || list[0].Name != "legacy" {
		t.Fatalf("List = %+v, %v", list, err)
	}
	if results := r.ListForValidation(); len(results) != 1 || results[0].Skill.Name != "legacy" {
		t.Fatalf("ListForValidation = %+v", results)
	}
	if _, err := r.Get("ghost"); err == nil {
		t.Fatal("removed skill resolves")
	}
}

func TestSkillFilesAuthoringIsStrict(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	unclosed := "---\nname: open\ndescription: Never closed\n"
	if _, err := r.CreateSkillFiles("open", map[string]*filebundle.Edit{"SKILL.md": skillText(unclosed)}); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("unclosed create = %v", err)
	}
	if v := r.ValidateDraft(map[string][]byte{"SKILL.md": []byte(unclosed)}); v.Valid {
		t.Fatal("unclosed draft accepted")
	}
	// Discovery stays lenient for existing skills.
	writeSkill(t, filepath.Join(root, "open"), unclosed)
	if _, err := r.Get("open"); err != nil {
		t.Fatalf("legacy unclosed skill = %v", err)
	}
	// Long lines used to end the scan and silently drop the rest of the body.
	long := strings.Repeat("x", 70<<10)
	if _, err := r.CreateSkillFiles("long", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("long", "") + long + "\ntail\n")}); err != nil {
		t.Fatal(err)
	}
	if skill, err := r.Get("long"); err != nil || !strings.HasSuffix(skill.Body, long+"\ntail") {
		t.Fatalf("long body truncated: %v", err)
	}
	big := manifest("big", "") + strings.Repeat("x", maxManifestBytes)
	if _, err := r.CreateSkillFiles("big", map[string]*filebundle.Edit{"SKILL.md": skillText(big)}); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("oversized manifest = %v", err)
	}
}

func TestSkillDraftsRejectImpossibleBundles(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	valid := []byte(manifest("draft", ""))
	for name, draft := range map[string]map[string][]byte{
		"parent and child": {"SKILL.md": valid, "a": nil, "a/b": nil},
		"manifest alias":   {"SKILL.md": valid, "skill.md": valid},
	} {
		if v := r.ValidateDraft(draft); v.Valid {
			t.Fatalf("%s: draft accepted", name)
		}
		if _, err := r.PreviewDraft(draft, ""); !errors.Is(err, filebundle.ErrInvalid) {
			t.Fatalf("%s: preview = %v", name, err)
		}
	}
	tooMany := map[string]*filebundle.Edit{"SKILL.md": skillText(string(valid))}
	for i := range filebundle.MaxTreeEntries {
		tooMany[fmt.Sprintf("f%d", i)] = skillText("")
	}
	if _, err := r.CreateSkillFiles("draft", tooMany); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("unlistable create = %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "draft")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("rejected create left a directory")
	}
	// 1,000 placeholders times 8 KiB of arguments would allocate ~8 MiB.
	amplifying := map[string][]byte{"SKILL.md": []byte(manifest("draft", "") + strings.Repeat("$ARGUMENTS ", 1000))}
	if _, err := r.PreviewDraft(amplifying, strings.Repeat("a", 8<<10)); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("amplified preview = %v", err)
	}
	if _, err := r.PreviewDraft(amplifying, "ok"); err != nil {
		t.Fatalf("bounded preview = %v", err)
	}
}

// Discovery must never see a rename between moving the directory and
// rewriting its frontmatter name.
func TestSkillDiscoveryWaitsForSaves(t *testing.T) {
	r, _, _ := filesTestRegistry(t)
	reader, err := NewRegistry(RegistryConfig{AutoInvoke: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateSkillFiles("alpha", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("alpha", ""))}); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		names := [2]string{"alpha", "beta"}
		for i := range 60 {
			from, to := names[i%2], names[(i+1)%2]
			tree, err := r.SkillFileTree(from)
			if err == nil {
				_, err = r.RenameSkill(from, to, tree.Revision)
			}
			if err != nil {
				done <- err
				return
			}
		}
		done <- nil
	}()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
			return
		default:
		}
		list, err := reader.ListAll()
		if err != nil {
			t.Fatal(err)
		}
		for _, skill := range list {
			if filepath.Base(skill.SourcePath) != skill.Name {
				t.Fatalf("observed a partial rename: %s in %s", skill.Name, skill.SourcePath)
			}
		}
	}
}

// Skills opt into filebundle's size bounds; agents keep the unbounded default.
func TestSkillFilesBoundFileSizes(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	huge := make([]byte, filebundle.MaxFileBytes+1)
	files := map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("big", "")), "asset": {Data: huge}}
	if _, err := r.CreateSkillFiles("big", files); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("oversized create = %v", err)
	}
	writeSkill(t, filepath.Join(root, "big"), manifest("big", ""))
	if err := os.WriteFile(filepath.Join(root, "big", "asset"), huge, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.ReadSkillFile("big", "asset"); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("oversized read = %v", err)
	}
	if tree := treeOf(t, r, "big"); revisionOf(tree, "asset") == nil {
		t.Fatalf("large files still list with streamed revisions: %+v", tree)
	}
}
