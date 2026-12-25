package runtime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMCPPolicyLegacyBareReferencesResumeWithoutAmbiguousTrust(t *testing.T) {
	for _, kind := range []string{"search", "user-and-search", "user", "builtin", "missing", "invalid"} {
		t.Run(kind, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			userRoot, err := agents.GetUserAgentsDir()
			must.NoErr(t, err)
			searchRoot := t.TempDir()
			name := "foo"
			cfg := &config.Config{Agents: config.AgentsConfig{UseBuiltin: true, SearchPaths: []string{searchRoot}}}
			write := func(root, body string) {
				dir := filepath.Join(root, name)
				must.NoErr(t, os.MkdirAll(dir, 0700))
				must.NoErr(t, os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(body), 0600))
			}
			if kind == "search" || kind == "user-and-search" {
				write(searchRoot, "name: foo\n")
			}
			if kind == "user" || kind == "user-and-search" {
				write(userRoot, "name: foo\n")
			}
			if kind == "invalid" {
				write(searchRoot, "name: [invalid\n")
			}
			if kind == "builtin" {
				name = "reviewer"
			}
			agent, err := LoadPersistedAgent(name, cfg)
			if kind == "invalid" {
				if err == nil {
					t.Fatal("invalid definition resumed")
				}
				return
			}
			must.NoErr(t, err)
			if kind == "missing" {
				if agent != nil {
					t.Fatal("missing definition resolved")
				}
				return
			}
			want := ""
			if kind == "user" || kind == "builtin" {
				want = name
			}
			if got := agents.PolicyIdentity(agent); got != want {
				t.Fatalf("legacy identity=%q want=%q", got, want)
			}
			if kind == "search" && agents.Reference(agent) != filepath.Join(searchRoot, name) {
				t.Fatalf("legacy search reference=%q", agents.Reference(agent))
			}
			if kind == "user-and-search" {
				fresh, err := LoadAgent(name, cfg)
				if err != nil || agents.PolicyIdentity(fresh) != name {
					t.Fatalf("withholding legacy trust mutated fresh registry loads: %v", err)
				}
			}
		})
	}
}
