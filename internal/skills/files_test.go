package skills

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/filebundle"
)

func filesTestRegistry(t *testing.T) (*Registry, string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	r, err := NewRegistry(RegistryConfig{AutoInvoke: true, NeverAuto: []string{"manual"}})
	if err != nil {
		t.Fatal(err)
	}
	return r, filepath.Join(home, "config", "term-llm", "skills"), home
}

func skillText(text string) *filebundle.Edit { return &filebundle.Edit{Data: []byte(text)} }

func manifest(name, extra string) string {
	return "---\nname: " + name + "\ndescription: Test skill\n" + extra + "---\nUse $ARGUMENTS[0].\n"
}

func treeOf(t *testing.T, r *Registry, name string) SkillFiles {
	t.Helper()
	tree, err := r.SkillFileTree(name)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func revisionOf(tree SkillFiles, file string) *string {
	for _, entry := range tree.Files {
		if entry.Path == file {
			return &entry.Revision
		}
	}
	return nil
}

func TestSkillFilesCreateCatalogAndUpdate(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	created, err := r.CreateSkillFiles("lint", map[string]*filebundle.Edit{
		"SKILL.md":           skillText(manifest("lint", "disable-model-invocation: false\n")),
		"scripts/run.sh":     {Data: []byte("#!/bin/sh\n"), Executable: new(true)},
		"assets/logo.bin":    {Data: []byte{0, 255}},
		"references/rule.md": skillText("rule"),
	})
	if err != nil || created.Name != "lint" || len(created.Revisions) != 4 {
		t.Fatalf("create = %+v, %v", created, err)
	}
	if _, err := r.CreateSkillFiles("model-only", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("model-only", "user-invocable: false\n"))}); err != nil {
		t.Fatal(err)
	}
	catalog := r.FilesCatalog()
	if len(catalog) != 2 || !catalog[1].Editable || catalog[1].Source != "user" || catalog[1].UserInvocable || !catalog[1].ModelInvocable {
		t.Fatalf("catalog = %+v", catalog)
	}
	tree := treeOf(t, r, "lint")
	if len(tree.Files) != 7 || tree.Revision == "" {
		t.Fatalf("tree = %+v", tree)
	}
	if runtime.GOOS != "windows" {
		if file, err := r.ReadSkillFile("lint", "scripts/run.sh"); err != nil || !file.Executable || file.Revision != *created.Revisions["scripts/run.sh"] {
			t.Fatalf("script = %+v, %v", file, err)
		}
	}

	update := map[string]*filebundle.Edit{"references/rule.md": nil, "references/new.md": skillText("new")}
	if _, err := r.UpdateSkillFiles("lint", update, map[string]*string{"references/rule.md": revisionOf(tree, "references/rule.md")}); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("update without a condition for every path = %v", err)
	}
	if _, err := r.UpdateSkillFiles("lint", update, map[string]*string{"references/rule.md": new("stale"), "references/new.md": nil}); !errors.Is(err, filebundle.ErrConflict) {
		t.Fatalf("stale update = %v", err)
	}
	saved, err := r.UpdateSkillFiles("lint", update, map[string]*string{"references/rule.md": revisionOf(tree, "references/rule.md"), "references/new.md": nil})
	if err != nil || saved.Revisions["references/rule.md"] != nil || saved.Revisions["references/new.md"] == nil {
		t.Fatalf("update = %+v, %v", saved, err)
	}
	if _, err := os.Stat(filepath.Join(root, "lint", "references", "rule.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("deleted file remains: %v", err)
	}
	if treeOf(t, r, "lint").Revision == tree.Revision {
		t.Fatal("tree revision did not change")
	}
}

func TestSkillFilesRejectInvalidSavesWithoutChanges(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	original := manifest("guide", "")
	if _, err := r.CreateSkillFiles("guide", map[string]*filebundle.Edit{"SKILL.md": skillText(original)}); err != nil {
		t.Fatal(err)
	}
	rev := revisionOf(treeOf(t, r, "guide"), "SKILL.md")
	for _, bad := range []string{
		manifest("other", ""),                    // name must match the directory
		"---\nname: guide\n---\nbody",            // description required
		manifest("guide", "context: sideways\n"), // invocation metadata
		manifest("guide", "tools:\n  - name: x\n"),
		"no frontmatter",
	} {
		_, err := r.UpdateSkillFiles("guide", map[string]*filebundle.Edit{"SKILL.md": skillText(bad), "notes.md": skillText("x")},
			map[string]*string{"SKILL.md": rev, "notes.md": nil})
		if !errors.Is(err, filebundle.ErrInvalid) {
			t.Fatalf("invalid manifest %q saved: %v", bad, err)
		}
	}
	for _, name := range []string{"../escape", "/abs", `a\b`, ".hidden", "Upper"} {
		if _, err := r.CreateSkillFiles(name, map[string]*filebundle.Edit{"SKILL.md": skillText(manifest(name, ""))}); !errors.Is(err, filebundle.ErrInvalid) {
			t.Fatalf("create %q = %v", name, err)
		}
	}
	for _, file := range []string{"../SKILL.md", "/etc/passwd", "a/../../b", `x\y`} {
		if _, err := r.UpdateSkillFiles("guide", map[string]*filebundle.Edit{file: skillText("x")}, map[string]*string{file: nil}); !errors.Is(err, filebundle.ErrInvalid) {
			t.Fatalf("update path %q = %v", file, err)
		}
	}
	if _, err := r.UpdateSkillFiles("guide", map[string]*filebundle.Edit{"SKILL.md": nil}, map[string]*string{"SKILL.md": rev}); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("manifest deletion = %v", err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "guide", "SKILL.md")); err != nil || string(data) != original {
		t.Fatalf("manifest changed: %q, %v", data, err)
	}
	if _, err := os.Stat(filepath.Join(root, "guide", "notes.md")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("invalid save wrote a file: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "other")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("invalid create reserved a name")
	}
}

func TestSkillFilesInvalidateLoadedSkills(t *testing.T) {
	r, _, _ := filesTestRegistry(t)
	peer, err := NewRegistry(RegistryConfig{AutoInvoke: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.CreateSkillFiles("cached", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("cached", ""))}); err != nil {
		t.Fatal(err)
	}
	if skill, err := peer.Get("cached"); err != nil || skill.Body != "Use $ARGUMENTS[0]." {
		t.Fatalf("initial = %+v, %v", skill, err)
	}
	rev := revisionOf(treeOf(t, r, "cached"), "SKILL.md")
	edited := strings.Replace(manifest("cached", ""), "Use", "Try", 1)
	if _, err := r.UpdateSkillFiles("cached", map[string]*filebundle.Edit{"SKILL.md": skillText(edited)}, map[string]*string{"SKILL.md": rev}); err != nil {
		t.Fatal(err)
	}
	if skill, err := peer.Get("cached"); err != nil || skill.Body != "Try $ARGUMENTS[0]." {
		t.Fatalf("another registry kept a stale skill: %+v, %v", skill, err)
	}
}

func TestSkillFilesRepairMalformedSkill(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	dir := filepath.Join(root, "broken")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: [\n---\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	catalog := r.FilesCatalog()
	if len(catalog) != 1 || catalog[0].Name != "broken" || catalog[0].Error == "" || !catalog[0].Editable {
		t.Fatalf("catalog = %+v", catalog)
	}
	if _, err := r.Get("broken"); err == nil {
		t.Fatal("malformed skill loaded")
	}
	rev := revisionOf(treeOf(t, r, "broken"), "SKILL.md")
	if _, err := r.UpdateSkillFiles("broken", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("broken", ""))}, map[string]*string{"SKILL.md": rev}); err != nil {
		t.Fatal(err)
	}
	if skill, err := r.Get("broken"); err != nil || skill.Description != "Test skill" {
		t.Fatalf("repaired skill = %+v, %v", skill, err)
	}
}

func TestSkillFilesReadOnlySourcesAndShadowing(t *testing.T) {
	r, root, home := filesTestRegistry(t)
	external := filepath.Join(home, ".skills", "shared")
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	original := manifest("shared", "")
	if err := os.WriteFile(filepath.Join(external, "SKILL.md"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	if file, err := r.ReadSkillFile("shared", "SKILL.md"); err != nil || string(file.Data) != original {
		t.Fatalf("read-only read = %+v, %v", file, err)
	}
	rev := revisionOf(treeOf(t, r, "shared"), "SKILL.md")
	if _, err := r.UpdateSkillFiles("shared", map[string]*filebundle.Edit{"SKILL.md": skillText(original)}, map[string]*string{"SKILL.md": rev}); !errors.Is(err, filebundle.ErrReadOnly) {
		t.Fatalf("read-only update = %v", err)
	}
	if err := r.RemoveSkill("shared", treeOf(t, r, "shared").Revision); !errors.Is(err, filebundle.ErrReadOnly) {
		t.Fatalf("read-only remove = %v", err)
	}
	if catalog := r.FilesCatalog(); len(catalog) != 1 || catalog[0].Editable || catalog[0].Source != "user" {
		t.Fatalf("catalog = %+v", catalog)
	}
	if _, err := r.CreateSkillFiles("shared", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("shared", "user-invocable: false\n"))}); err != nil {
		t.Fatal(err)
	}
	if catalog := r.FilesCatalog(); len(catalog) != 1 || !catalog[0].Editable || catalog[0].UserInvocable {
		t.Fatalf("user copy should shadow and hide the read-only copy: %+v", catalog)
	}
	if _, err := os.Stat(filepath.Join(root, "shared", "SKILL.md")); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(external, "SKILL.md")); string(data) != original {
		t.Fatal("read-only source changed")
	}
}

func TestSkillFilesRenameAndRemove(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	text := "---\n# keep\nname: 'draft'   # quoted\ndescription: draft name in body stays\n---\ndraft body\n"
	if _, err := r.CreateSkillFiles("draft", map[string]*filebundle.Edit{"SKILL.md": skillText(text), "notes/a.md": skillText("a")}); err != nil {
		t.Fatal(err)
	}
	tree := treeOf(t, r, "draft")
	if _, err := r.RenameSkill("draft", "final", "stale"); !errors.Is(err, filebundle.ErrConflict) {
		t.Fatalf("stale rename = %v", err)
	}
	if _, err := r.RenameSkill("draft", "Bad Name", tree.Revision); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("invalid rename = %v", err)
	}
	if _, err := r.CreateSkillFiles("taken", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("taken", ""))}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.RenameSkill("draft", "taken", tree.Revision); !errors.Is(err, filebundle.ErrConflict) {
		t.Fatalf("rename over existing = %v", err)
	}
	if _, err := r.Get("draft"); err != nil {
		t.Fatal(err) // warm the cache
	}
	renamed, err := r.RenameSkill("draft", "final", tree.Revision)
	if err != nil || renamed.Name != "final" || renamed.Revisions["SKILL.md"] == nil {
		t.Fatalf("rename = %+v, %v", renamed, err)
	}
	data, err := os.ReadFile(filepath.Join(root, "final", "SKILL.md"))
	if want := strings.Replace(text, "'draft'", "'final'", 1); err != nil || string(data) != want {
		t.Fatalf("renamed manifest = %q, %v", data, err)
	}
	if _, err := r.Get("draft"); err == nil {
		t.Fatal("stale cached skill after rename")
	}
	if skill, err := r.Get("final"); err != nil || skill.Body != "draft body" {
		t.Fatalf("renamed skill = %+v, %v", skill, err)
	}

	tree = treeOf(t, r, "final")
	if err := os.WriteFile(filepath.Join(root, "final", "late.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.RemoveSkill("final", tree.Revision); !errors.Is(err, filebundle.ErrConflict) {
		t.Fatalf("remove after an unseen change = %v", err)
	}
	if err := r.RemoveSkill("final", ""); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("remove without revision = %v", err)
	}
	if err := r.RemoveSkill("final", treeOf(t, r, "final").Revision); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 || entries[0].Name() != "taken" {
		t.Fatalf("remove left %v, %v", entries, err)
	}
	if _, err := r.Get("final"); err == nil {
		t.Fatal("removed skill still resolves")
	}
}

func TestSkillFilesRejectLinks(t *testing.T) {
	r, root, home := filesTestRegistry(t)
	if _, err := r.CreateSkillFiles("linked", map[string]*filebundle.Edit{"SKILL.md": skillText(manifest("linked", ""))}); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(home, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	before := treeOf(t, r, "linked")
	if err := os.Symlink(outside, filepath.Join(root, "linked", "out")); err != nil {
		t.Skipf("symbolic links unavailable: %v", err)
	}
	after := treeOf(t, r, "linked")
	if len(after.Files) != len(before.Files) || after.Revision == before.Revision {
		t.Fatalf("link listed or ignored by revision: %+v", after)
	}
	if _, err := r.ReadSkillFile("linked", "out/secret"); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("read through link = %v", err)
	}
	if _, err := r.UpdateSkillFiles("linked", map[string]*filebundle.Edit{"out/new": skillText("x")}, map[string]*string{"out/new": nil}); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("write through link = %v", err)
	}
	if err := os.Symlink(filepath.Join(root, "linked"), filepath.Join(root, "alias")); err != nil {
		t.Fatal(err)
	}
	if _, err := r.SkillFileTree("alias"); err == nil {
		t.Fatal("linked skill directory opened")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("wrote outside the skill: %v", entries)
	}
}

func TestSkillDraftValidateAndPreview(t *testing.T) {
	r, root, _ := filesTestRegistry(t)
	if v := r.ValidateDraft(map[string][]byte{"SKILL.md": []byte("---\nname: x\n---\n")}); v.Valid || !strings.Contains(v.Error, "description") {
		t.Fatalf("invalid draft = %+v", v)
	}
	if v := r.ValidateDraft(map[string][]byte{"notes.md": nil}); v.Valid {
		t.Fatalf("draft without manifest = %+v", v)
	}
	draft := map[string][]byte{
		"SKILL.md":           []byte(manifest("manual", "argument-hint: <file>\nallowed-tools: []\nmcp: [github]\n")),
		"references/b.md":    nil,
		"references/a.md":    nil,
		"scripts/nested/x":   nil,
		"assets/picture.png": {0xff},
	}
	v := r.ValidateDraft(draft)
	if !v.Valid || v.Skill.ModelInvocable || !v.Skill.UserInvocable || v.Skill.AllowedTools == nil || len(*v.Skill.AllowedTools) != 0 || v.Skill.ArgumentHint != "<file>" {
		t.Fatalf("valid draft = %+v %+v", v, v.Skill)
	}
	preview, err := r.PreviewDraft(draft, `"main.go" extra`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"# Skill: manual", "Use main.go.", filepath.Join(root, "manual"), "    a.md\n    b.md\n", "picture.png"} {
		if !strings.Contains(preview.Instructions, want) {
			t.Fatalf("preview lacks %q:\n%s", want, preview.Instructions)
		}
	}
	if strings.Contains(preview.Instructions, "nested") {
		t.Fatal("preview listed a nested script like discovery would not")
	}
	if _, err := r.PreviewDraft(draft, `"unterminated`); !errors.Is(err, filebundle.ErrInvalid) {
		t.Fatalf("bad arguments = %v", err)
	}
	if _, err := os.Stat(root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("draft operations touched the skill directory")
	}
}
