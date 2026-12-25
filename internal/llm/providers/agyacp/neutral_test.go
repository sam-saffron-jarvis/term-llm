package agyacp

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNeutralIsOwnGitRootAndRejectsContamination(t *testing.T) {
	root := t.TempDir()
	neutral := filepath.Join(root, "neutral")
	must.NoErr(t, privateDir(neutral))
	must.NoErr(t, prepareNeutral(neutral))
	must.NoErr(t, validateNeutral(neutral))
	// Ambient git overrides must not make an unsafe directory look isolated.
	t.Setenv("GIT_WORK_TREE", root)
	t.Setenv("GIT_DIR", filepath.Join(neutral, ".git"))
	must.NoErr(t, os.WriteFile(filepath.Join(neutral, "AGENTS.md"), []byte("shadow"), 0600))
	if err := validateNeutral(neutral); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("%v", err)
	}
	must.NoErr(t, os.Remove(filepath.Join(neutral, "AGENTS.md")))
	must.NoErr(t, os.RemoveAll(filepath.Join(neutral, ".git")))
	if err := validateNeutral(neutral); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("missing boundary: %v", err)
	}
}
func TestNeutralRejectsGitFileOrAncestorRepository(t *testing.T) {
	parent := t.TempDir()
	must.NoErr(t, prepareNeutral(parent))
	child := filepath.Join(parent, "neutral")
	must.NoErr(t, privateDir(child))
	if err := validateNeutral(child); err == nil {
		t.Fatal("accepted ancestor git root")
	}
	must.NoErr(t, os.WriteFile(filepath.Join(child, ".git"), []byte("gitdir: ../.git\n"), 0600))
	if err := validateNeutral(child); err == nil {
		t.Fatal("accepted gitdir indirection")
	}
}

func TestNeutralContaminationIsRejectedBeforeAgentSpawn(t *testing.T) {
	p := fixtureProvider(t)
	must.NoErr(t, prepareRoot(p.root))
	neutral := filepath.Join(p.root, "neutral")
	must.NoErr(t, os.WriteFile(filepath.Join(neutral, "AGENTS.md"), []byte("untrusted"), 0600))
	p.command = func(string, ...string) *exec.Cmd { t.Fatal("spawn reached despite contaminated neutral"); return nil }
	if _, err := drain(t, p, request("hello"), ""); err == nil || !strings.Contains(err.Error(), neutral) {
		t.Fatalf("%v", err)
	}
}
