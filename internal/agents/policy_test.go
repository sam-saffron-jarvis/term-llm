package agents

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPolicyIdentity(t *testing.T) {
	for _, kind := range []string{"user", "builtin", "search-path", "local"} {
		t.Run(kind, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			root := filepath.Join(home, "term-llm", "agents")
			cfg := RegistryConfig{UseBuiltin: true}
			want := "reviewer"
			if kind == "search-path" || kind == "local" {
				root = t.TempDir()
				want = ""
				cfg.SearchPaths = []string{root}
			}
			var agent *Agent
			var err error
			if kind != "builtin" {
				dir := filepath.Join(root, "reviewer")
				must.NoErr(t, os.MkdirAll(dir, 0700))
				must.NoErr(t, os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: self-declared\nsession_history: true\n"), 0600))
				if kind == "local" {
					agent, err = LoadFromPath(dir)
				}
			}
			registry, e := NewRegistry(cfg)
			must.NoErr(t, e)
			if kind != "local" {
				agent, err = registry.Get("reviewer")
			}
			must.NoErr(t, err)
			if got := PolicyIdentity(agent); got != want {
				t.Fatalf("PolicyIdentity=%q, want %q", got, want)
			}
			history := want
			if kind == "builtin" { // reviewer does not opt in
				history = ""
			}
			if got := SessionHistoryIdentity(agent); got != history || SessionHistoryIdentity(WithoutPolicyIdentity(agent)) != "" {
				t.Fatalf("history identity=%q, want %q; ambiguous resumes must have none", got, history)
			}
			if kind != "builtin" && agent.Name != "self-declared" {
				t.Fatal("test must retain self-declared name")
			}
			if kind == "search-path" && agent.Source.SourceName() != "search-path" {
				t.Fatal("dishonest source label")
			}
			if kind == "user" {
				if Reference(agent) != "reviewer" {
					t.Fatalf("reference=%q", Reference(agent))
				}
			}
			if kind == "local" || kind == "search-path" {
				if Reference(agent) != agent.SourcePath {
					t.Fatal("local reference lost path")
				}
			}
		})
	}
	if PolicyIdentity(nil) != "" || PolicyIdentity(&Agent{Name: "reviewer", Source: SourceUser}) != "" {
		t.Fatal("unresolved name granted identity")
	}
}
