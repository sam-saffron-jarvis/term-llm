package skills

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNewSetupLazilyBuildsPromptMetadata(t *testing.T) {
	origWD, err := os.Getwd()
	must.NoErr(t, err)
	defer func() { _ = os.Chdir(origWD) }()

	tmp := t.TempDir()
	must.NoErr(t, os.Chdir(tmp))

	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, ".codex"))

	skillDir := filepath.Join(tmp, ".skills", "test-skill")
	must.NoErr(t, os.MkdirAll(skillDir, 0755))
	must.NoErr(t, os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(`---
name: test-skill
description: "A test skill"
---

# Test Skill
`), 0644))

	setup, err := NewSetupWithOptions(&config.SkillsConfig{
		Enabled:               true,
		AutoInvoke:            true,
		MetadataBudgetTokens:  8000,
		MaxVisibleSkills:      8,
		IncludeProjectSkills:  true,
		IncludeEcosystemPaths: false,
	}, SetupOptions{})
	must.NoErr(t, err, "NewSetupWithOptions() error")
	if setup == nil {
		t.Fatal("NewSetupWithOptions() = nil, want non-nil")
	}

	if setup.XML != "" {
		t.Fatalf("setup.XML = %q before metadata generation, want empty", setup.XML)
	}
	if len(setup.Skills) != 0 {
		t.Fatalf("len(setup.Skills) = %d before metadata generation, want 0", len(setup.Skills))
	}
	if setup.TotalSkills != 0 {
		t.Fatalf("setup.TotalSkills = %d before metadata generation, want 0", setup.TotalSkills)
	}
	if setup.HasOverflow {
		t.Fatal("setup.HasOverflow = true before metadata generation, want false")
	}
	if setup.HasSkillsXML() {
		t.Fatal("HasSkillsXML() = true before metadata generation, want false")
	}

	must.NoErr(t, setup.EnsurePromptMetadata(), "EnsurePromptMetadata() error")
	if !setup.HasSkillsXML() {
		t.Fatal("HasSkillsXML() = false, want true after metadata generation")
	}
	if !strings.Contains(setup.XML, "<available_skills>") {
		t.Fatalf("setup.XML missing <available_skills>: %q", setup.XML)
	}
	if !strings.Contains(setup.XML, "<name>test-skill</name>") {
		t.Fatalf("setup.XML missing test skill entry: %q", setup.XML)
	}
	if setup.TotalSkills != 1 {
		t.Fatalf("setup.TotalSkills = %d, want 1", setup.TotalSkills)
	}
	if setup.HasOverflow {
		t.Fatal("setup.HasOverflow = true, want false")
	}
}

func TestNewSetupReturnsNilWhenNoValidSkillsExist(t *testing.T) {
	origWD, err := os.Getwd()
	must.NoErr(t, err)
	defer func() { _ = os.Chdir(origWD) }()

	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, ".config"))
	t.Setenv("CODEX_HOME", filepath.Join(tmp, ".codex"))
	must.NoErr(t, os.Mkdir(filepath.Join(tmp, ".git"), 0755))
	must.NoErr(t, os.MkdirAll(filepath.Join(tmp, ".skills", "broken"), 0755))
	must.NoErr(t, os.WriteFile(filepath.Join(tmp, ".skills", "broken", "SKILL.md"), []byte(`---
name: Broken
---
`), 0644))
	must.NoErr(t, os.Chdir(tmp))

	setup, err := NewSetupWithOptions(&config.SkillsConfig{
		Enabled:               true,
		AutoInvoke:            true,
		MetadataBudgetTokens:  8000,
		MaxVisibleSkills:      8,
		IncludeProjectSkills:  true,
		IncludeEcosystemPaths: false,
	}, SetupOptions{})
	must.NoErr(t, err, "NewSetupWithOptions() error")
	if setup != nil {
		t.Fatalf("NewSetupWithOptions() = %#v, want nil when no valid skills are available", setup)
	}
}
