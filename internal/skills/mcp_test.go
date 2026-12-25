package skills

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func mcpSkill(field string) string {
	return "---\nname: mcp-skill\ndescription: Skill with MCP declarations\n" + field + "---\n# Body\n"
}

func TestParseSkillMDContent_MCPFormats(t *testing.T) {
	tests := []struct {
		name  string
		field string
		want  []string
	}{
		{name: "omitted"},
		{name: "null", field: "mcp: null\n"},
		{name: "empty value", field: "mcp:\n"},
		{name: "empty list", field: "mcp: []\n"},
		{name: "empty string", field: "mcp: \"\"\n"},
		{name: "whitespace string", field: "mcp: \"   \"\n"},
		{name: "flow list", field: "mcp: [github, linear]\n", want: []string{"github", "linear"}},
		{name: "block list", field: "mcp:\n  - github\n  - linear\n", want: []string{"github", "linear"}},
		{name: "agent object list", field: "mcp:\n  - name: github\n  - name: linear\n", want: []string{"github", "linear"}},
		{name: "mixed string and object list", field: "mcp:\n  - github\n  - name: linear\n", want: []string{"github", "linear"}},
		{name: "single string", field: "mcp: github\n", want: []string{"github"}},
		{name: "comma-separated string", field: "mcp: \" github , linear , \"\n", want: []string{"github", "linear"}},
		{name: "dedup preserves order and case", field: "mcp: [GitHub, \" linear \", {name: GitHub}, github, linear]\n", want: []string{"GitHub", "linear", "github"}},
		{name: "comma string dedup", field: "mcp: linear, github, linear\n", want: []string{"linear", "github"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for _, loadBody := range []bool{false, true} {
				skill, err := ParseSkillMDContent(mcpSkill(tt.field), loadBody)
				if err != nil {
					t.Fatalf("ParseSkillMDContent(loadBody=%v) error = %v", loadBody, err)
				}
				if !reflect.DeepEqual(skill.MCP, tt.want) {
					t.Fatalf("loadBody=%v: skill.MCP = %#v, want %#v", loadBody, skill.MCP, tt.want)
				}
				if _, leaked := skill.Extras["mcp"]; leaked {
					t.Fatalf("loadBody=%v: mcp leaked into Extras: %#v", loadBody, skill.Extras)
				}
			}
		})
	}
}

func TestParseSkillMDContent_MCPInvalid(t *testing.T) {
	tests := []struct {
		name  string
		field string
	}{
		{name: "integer", field: "mcp: 123\n"},
		{name: "boolean", field: "mcp: true\n"},
		{name: "top-level mapping", field: "mcp:\n  name: github\n"},
		{name: "empty list item", field: "mcp: [github, \"\"]\n"},
		{name: "blank list item", field: "mcp: [\"   \"]\n"},
		{name: "integer list item", field: "mcp: [123]\n"},
		{name: "boolean list item", field: "mcp: [true]\n"},
		{name: "null list item", field: "mcp: [null]\n"},
		{name: "nested list item", field: "mcp: [[github]]\n"},
		{name: "empty object item", field: "mcp: [{}]\n"},
		{name: "object empty name", field: "mcp:\n  - name: \"\"\n"},
		{name: "object blank name", field: "mcp:\n  - name: \"   \"\n"},
		{name: "object non-string name", field: "mcp:\n  - name: 42\n"},
		{name: "object wrong key", field: "mcp:\n  - server: github\n"},
		{name: "object extra command field", field: "mcp:\n  - name: github\n    command: npx server\n"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := ParseSkillMDContent(mcpSkill(tt.field), false); err == nil {
				t.Fatalf("ParseSkillMDContent() accepted invalid mcp %q", tt.field)
			}
		})
	}
}

func TestActivatorPropagatesMCP(t *testing.T) {
	registry := testInvocationRegistry(t, map[string]string{
		"triage": `---
name: triage
description: Triage issues
mcp: [github, linear]
---
Triage $ARGUMENTS.
`,
		"agent-style": `---
name: agent-style
description: Agent-style MCP list
mcp:
  - name: github
  - name: sentry
---
Inspect issues.
`,
		"plain": `---
name: plain
description: No MCP servers
---
Plain workflow.
`,
	})
	registry.config.AutoInvoke = true
	activator := NewActivator(registry)

	// Activate (user and model origins) propagates MCP and does not alias cached Skill.MCP.
	for _, origin := range []SkillActivationOrigin{SkillActivationUser, SkillActivationModel} {
		act, err := activator.Activate(ActivationRequest{Name: "triage", Origin: origin})
		if err != nil {
			t.Fatalf("Activate(%s) error = %v", origin, err)
		}
		if want := []string{"github", "linear"}; !reflect.DeepEqual(act.MCP, want) {
			t.Fatalf("Activate(%s).MCP = %#v, want %#v", origin, act.MCP, want)
		}
		act.MCP[0] = "mutated"
		again, err := activator.Activate(ActivationRequest{Name: "triage", Origin: origin})
		if err != nil {
			t.Fatalf("second Activate(%s) error = %v", origin, err)
		}
		if want := []string{"github", "linear"}; !reflect.DeepEqual(again.MCP, want) {
			t.Fatalf("mutating Activation.MCP aliased cached skill: got %#v, want %#v", again.MCP, want)
		}
	}

	// Preload propagates MCP and does not alias cached Skill.MCP.
	preloaded, err := activator.Preload("agent-style")
	must.NoErr(t, err, "Preload() error")
	if want := []string{"github", "sentry"}; !reflect.DeepEqual(preloaded.MCP, want) {
		t.Fatalf("Preload().MCP = %#v, want %#v", preloaded.MCP, want)
	}
	preloaded.MCP[0] = "mutated"
	preloadedAgain, err := activator.Preload("agent-style")
	must.NoErr(t, err, "second Preload() error")
	if want := []string{"github", "sentry"}; !reflect.DeepEqual(preloadedAgain.MCP, want) {
		t.Fatalf("mutating Preload().MCP aliased cached skill: got %#v, want %#v", preloadedAgain.MCP, want)
	}

	// Omitted mcp stays nil on both Activate and Preload.
	plainAct, err := activator.Activate(ActivationRequest{Name: "plain", Origin: SkillActivationUser})
	if err != nil || plainAct.MCP != nil {
		t.Fatalf("Activate(plain).MCP = %#v, err = %v; want nil", plainAct.MCP, err)
	}
	plainPreload, err := activator.Preload("plain")
	if err != nil || plainPreload.MCP != nil {
		t.Fatalf("Preload(plain).MCP = %#v, err = %v; want nil", plainPreload.MCP, err)
	}
}

func TestRegistryListClonesMCPAndValidationReportsInvalidMCP(t *testing.T) {
	root := t.TempDir()
	for name, content := range map[string]string{
		"good":    "---\nname: good\ndescription: valid mcp\nmcp: [github, linear]\n---\nBody\n",
		"bad-mcp": "---\nname: bad-mcp\ndescription: invalid mcp\nmcp:\n  - name: github\n    command: nope\n---\nBody\n",
	} {
		dir := filepath.Join(root, name)
		must.NoErr(t, os.MkdirAll(dir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644))
	}

	r := &Registry{
		searchPaths:  []searchPath{{path: root, source: SourceLocal}},
		shadowCounts: make(map[string]int),
		cache:        make(map[string]*Skill),
	}

	first, err := r.List()
	must.NoErr(t, err, "List() error")
	if len(first) != 1 || !reflect.DeepEqual(first[0].MCP, []string{"github", "linear"}) {
		t.Fatalf("List() = %+v", first)
	}
	first[0].MCP[0] = "mutated"

	second, err := r.List()
	must.NoErr(t, err, "second List() error")
	if !reflect.DeepEqual(second[0].MCP, []string{"github", "linear"}) {
		t.Fatalf("List() cache aliased MCP slice: %#v", second[0].MCP)
	}

	results := r.ListForValidation()
	var sawBadErr bool
	for _, res := range results {
		if strings.HasSuffix(res.Path, "bad-mcp") && res.Err != nil && strings.Contains(res.Err.Error(), "mcp[0]") {
			sawBadErr = true
		}
	}
	if !sawBadErr {
		t.Fatalf("ListForValidation() did not report invalid mcp entry: %+v", results)
	}
}
