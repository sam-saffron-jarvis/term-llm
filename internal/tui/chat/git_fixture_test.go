package chat

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Templates live until TestMain's cleanup. Each test gets a full copy, never
// shared Git objects, an index, config, or a working tree it can mutate.
var chatGitFixtures = struct {
	sync.Mutex
	ready map[string]bool
}{ready: make(map[string]bool)}

func copyChatGitFixture(t *testing.T, name, filename, content string) string {
	t.Helper()
	fixture := filepath.Join(chatTestFixtureRoot, name)
	chatGitFixtures.Lock()
	err := func() error {
		if chatGitFixtures.ready[name] {
			return nil
		}
		if err := os.MkdirAll(fixture, 0755); err != nil {
			return err
		}
		run := func(args ...string) error {
			// Keep background maintenance from modifying the template after the
			// command exits, while its files may already be getting copied. Older
			// Git versions use auto-gc directly.
			cmd := exec.Command("git", append([]string{"-c", "maintenance.auto=false", "-c", "gc.auto=0"}, args...)...)
			cmd.Dir = fixture
			cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				return fmt.Errorf("git %v: %w: %s", args, err, out)
			}
			return nil
		}
		if err := run("init", "-q"); err != nil {
			return err
		}
		configPath := filepath.Join(fixture, ".git", "config")
		configData, err := os.ReadFile(configPath)
		if err != nil {
			return err
		}
		configData = append(configData, []byte("\n[user]\n\tname = Test User\n\temail = test@example.com\n")...)
		if err := os.WriteFile(configPath, configData, 0644); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(fixture, filename), []byte(content), 0644); err != nil {
			return err
		}
		if err := run("add", filename); err != nil {
			return err
		}
		if err := run("commit", "-qm", "base"); err != nil {
			return err
		}
		chatGitFixtures.ready[name] = true
		return nil
	}()
	chatGitFixtures.Unlock()
	must.NoErr(t, err, "prepare Git fixture")
	dir := t.TempDir()
	must.NoErr(t, os.CopyFS(dir, os.DirFS(fixture)), "copy Git fixture")
	return dir
}
