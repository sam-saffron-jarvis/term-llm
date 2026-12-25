package gitcommit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

var (
	unbornRepoTemplate    string
	baseRepoTemplate      string
	bareRepoTemplate      string
	publishRepoTemplate   string
	publishRemoteTemplate string
)

func TestMain(m *testing.M) {
	tmpRoot, err := os.MkdirTemp("", "term-llm-gitcommit-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create gitcommit template root: %v\n", err)
		os.Exit(1)
	}
	if err := initGitCommitTestTemplates(tmpRoot); err != nil {
		_ = os.RemoveAll(tmpRoot)
		fmt.Fprintf(os.Stderr, "init gitcommit templates: %v\n", err)
		os.Exit(1)
	}
	code := m.Run()
	_ = os.RemoveAll(tmpRoot)
	os.Exit(code)
}

func runGitTemplate(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = gitEnvironment(nil)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("git %v: %w\n%s", args, err, out)
	}
	return nil
}

func initGitCommitTestTemplates(root string) error {
	unbornRepoTemplate = filepath.Join(root, "unborn")
	if err := os.MkdirAll(unbornRepoTemplate, 0o755); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q"},
		{"config", "user.name", "Test User"},
		{"config", "user.email", "test@example.com"},
	} {
		if err := runGitTemplate(unbornRepoTemplate, args...); err != nil {
			return err
		}
	}

	baseRepoTemplate = filepath.Join(root, "base")
	if err := os.CopyFS(baseRepoTemplate, os.DirFS(unbornRepoTemplate)); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(baseRepoTemplate, "base.txt"), []byte("base\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"add", "-A"},
		{"commit", "-qm", "base"},
	} {
		if err := runGitTemplate(baseRepoTemplate, args...); err != nil {
			return err
		}
	}

	bareRepoTemplate = filepath.Join(root, "bare")
	if err := os.MkdirAll(bareRepoTemplate, 0o755); err != nil {
		return err
	}
	if err := runGitTemplate(bareRepoTemplate, "init", "--bare", "-q"); err != nil {
		return err
	}

	publishRepoTemplate = filepath.Join(root, "publish-repo")
	publishRemoteTemplate = filepath.Join(root, "publish-remote")
	if err := os.CopyFS(publishRepoTemplate, os.DirFS(baseRepoTemplate)); err != nil {
		return err
	}
	if err := os.CopyFS(publishRemoteTemplate, os.DirFS(bareRepoTemplate)); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"branch", "-M", "main"},
		{"remote", "add", "origin", publishRemoteTemplate},
		{"push", "-q", "origin", "main"},
		{"commit", "--allow-empty", "-qm", "A new commit"},
	} {
		if err := runGitTemplate(publishRepoTemplate, args...); err != nil {
			return err
		}
	}
	return nil
}

func copyRepoTemplate(t *testing.T, templateDir string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	if err := os.CopyFS(dir, os.DirFS(templateDir)); err != nil {
		t.Fatalf("copy git template %s: %v", templateDir, err)
	}
	return dir
}

func copyBareRepoTemplate(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "remote")
	must.NoErr(t, os.CopyFS(dir, os.DirFS(bareRepoTemplate)), "copy bare git template")
	return dir
}

func copyPublishTemplates(t *testing.T) (string, string) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "repo")
	remote := filepath.Join(t.TempDir(), "remote")
	must.NoErr(t, os.CopyFS(dir, os.DirFS(publishRepoTemplate)), "copy publish repo template")
	must.NoErr(t, os.CopyFS(remote, os.DirFS(publishRemoteTemplate)), "copy publish remote template")
	cfgPath := filepath.Join(dir, ".git", "config")
	raw, err := os.ReadFile(cfgPath)
	must.NoErr(t, err, "read copied git config")
	updated := strings.ReplaceAll(string(raw), publishRemoteTemplate, remote)
	must.NoErr(t, os.WriteFile(cfgPath, []byte(updated), 0o644), "update copied git config")
	return dir, remote
}
