package swarm

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func writeManifestFixture(t *testing.T, source string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "swarm.js")
	must.NoErr(t, os.WriteFile(path, []byte(source), 0o600))
	return path
}

func TestBuildPlanJSComputedRoster(t *testing.T) {
	const source = `
const rows = [
  {agent: 'developer', model: 'chatgpt:gpt-6.2-sol-medium', count: 28},
  {agent: 'codebase', model: 'anthropic:claude-sonnet-4-6'},
  {agent: 'developer'},
];
const agents = rows.map((row, i) => ({...row, prompt: 'Inspect group ' + i}));
export default {agents};
`
	const fallback = "openai:gpt-5.4"
	plan, err := BuildPlan(t.Context(), Options{File: writeManifestFixture(t, source), Model: fallback})
	must.NoErr(t, err)
	if len(plan.Members) != 30 {
		t.Fatalf("member count = %d, want 30", len(plan.Members))
	}
	for i, got := range plan.Members {
		want := Member{
			ID:     fmt.Sprintf("w%02d", i+1),
			Agent:  "developer",
			Model:  "chatgpt:gpt-6.2-sol-medium",
			Prompt: "Inspect group 0",
		}
		switch i {
		case 28:
			want.Agent, want.Model, want.Prompt = "codebase", "anthropic:claude-sonnet-4-6", "Inspect group 1"
		case 29:
			want.Model, want.Prompt = fallback, "Inspect group 2"
		}
		if got != want {
			t.Errorf("member %d = %+v, want %+v", i+1, got, want)
		}
	}
}

func TestBuildPlanJSTools(t *testing.T) {
	const agents = `agents: [{agent: 'developer', prompt: 'Inspect'}]`
	const customTools = `, tools: ['board_read', {
    name: 'bump', description: 'Increment the counter',
    parameters: {type: 'object', properties: {}},
    execute(args, ctx) { return {by: ctx.id}; },
  }]`
	for _, tc := range []struct {
		name     string
		tools    string
		override []string
		want     []string
	}{
		{name: "omitted", want: []string{"board_post", "board_read"}},
		{name: "null", tools: `, tools: null`, want: []string{"board_post", "board_read"}},
		{name: "empty", tools: `, tools: []`},
		{name: "custom", tools: customTools, want: []string{"board_read", "bump"}},
		{name: "replace", tools: customTools, override: []string{"board_post"}, want: []string{"board_post"}},
		{name: "select custom", tools: customTools, override: []string{"bump"}, want: []string{"bump"}},
		{name: "disable", tools: customTools, override: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeManifestFixture(t, `export default {`+agents+tc.tools+`};`)
			plan, err := BuildPlan(t.Context(), Options{File: path, Tools: tc.override})
			must.NoErr(t, err)

			var names []string
			for _, def := range plan.Tools {
				names = append(names, def.Name)
				if def.Name == "bump" {
					want := Definition{
						Name:        "bump",
						Description: "Increment the counter",
						Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
					}
					if !reflect.DeepEqual(def, want) || plan.Source == "" {
						t.Errorf("custom tool = %+v, want %+v with retained JS source", def, want)
					}
				}
			}
			// The contract requires both defaults, not a particular default order.
			if tc.name == "omitted" || tc.name == "null" {
				slices.Sort(names)
			}
			if !slices.Equal(names, tc.want) {
				t.Errorf("tools = %v, want %v", names, tc.want)
			}
		})
	}
}

func TestBuildPlanJSRejectsMalformedManifest(t *testing.T) {
	const agent = `{agent: 'developer', prompt: 'Inspect'}`
	for _, tc := range []struct {
		name string
		spec string
	}{
		{"root array", `[]`},
		{"missing agents", `{}`},
		{"agents not an array", `{agents: ` + agent + `}`},
		{"agent not an object", `{agents: ['developer']}`},
		{"unknown assignment field", `{agents: [{...` + agent + `, extra: true}]}`},
		{"zero count", `{agents: [{...` + agent + `, count: 0}]}`},
		{"negative count", `{agents: [{...` + agent + `, count: -1}]}`},
		{"fractional count", `{agents: [{...` + agent + `, count: 1.5}]}`},
		{"string count", `{agents: [{...` + agent + `, count: '2'}]}`},
		{"combined count over limit", `{agents: [{...` + agent + `, count: 65}, {...` + agent + `, count: 64}]}`},
		{"tools not an array", `{agents: [` + agent + `], tools: 'board_read'}`},
		{"nonfunction execute", `{agents: [` + agent + `], tools: [{
			name: 'bump', description: 'Increment', parameters: {type: 'object'}, execute: 'bump',
		}]}`},
		{"descriptor shadows builtin", `{agents: [` + agent + `], tools: [{
			name: 'board_post', description: 'Replacement', parameters: {type: 'object'}, execute() {},
		}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeManifestFixture(t, `export default `+tc.spec+`;`)
			if _, err := BuildPlan(t.Context(), Options{File: path}); err == nil {
				t.Fatal("BuildPlan accepted malformed manifest")
			}
		})
	}
}
