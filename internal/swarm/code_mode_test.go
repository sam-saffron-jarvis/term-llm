//go:build !js

package swarm

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestParseCodeModeData(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     string
		members []Member
		tools   []Definition
		opts    CodeOptions
	}{
		{
			name: "homogeneous with default board",
			raw:  `{"agents":[{"agent":"developer","prompt":"Suggest a test.","count":2}],"label":"Tests","concurrency":2,"max_turns":3}`,
			members: []Member{
				{ID: "w01", Agent: "developer", Prompt: "Suggest a test."},
				{ID: "w02", Agent: "developer", Prompt: "Suggest a test."},
			},
			tools: []Definition{{Name: "board_read"}, {Name: "board_post"}},
			opts:  CodeOptions{Label: "Tests", Concurrency: 2, MaxTurns: 3},
		},
		{
			name: "mixed agent and model precedence",
			raw: `{"model":" openai:default ","agents":[
				{"agent":"codebase","prompt":"Trace ownership.","model":" anthropic:override "},
				{"agent":"developer","prompt":"Suggest a test.","count":2}
			],"tools":["board_post"]}`,
			members: []Member{
				{ID: "w01", Agent: "codebase", Model: "anthropic:override", Prompt: "Trace ownership."},
				{ID: "w02", Agent: "developer", Model: "openai:default", Prompt: "Suggest a test."},
				{ID: "w03", Agent: "developer", Model: "openai:default", Prompt: "Suggest a test."},
			},
			tools: []Definition{{Name: "board_post"}},
		},
		{
			name:    "explicit empty tools",
			raw:     `{"agents":[{"agent":"developer","prompt":"Work independently."}],"tools":[],"concurrency":0,"max_turns":0}`,
			members: []Member{{ID: "w01", Agent: "developer", Prompt: "Work independently."}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, opts, err := ParseCodeMode(t.Context(), json.RawMessage(tc.raw))
			must.NoErr(t, err)
			if plan.Source != "" || opts != tc.opts || !reflect.DeepEqual(plan.Members, tc.members) {
				t.Errorf("got source %q, options %+v, members %+v; want no source, options %+v, members %+v", plan.Source, opts, plan.Members, tc.opts, tc.members)
			}
			if !(len(plan.Tools) == 0 && len(tc.tools) == 0) && !reflect.DeepEqual(plan.Tools, tc.tools) {
				t.Errorf("tools = %+v, want %+v", plan.Tools, tc.tools)
			}
		})
	}
}

func TestParseCodeModeSourceTool(t *testing.T) {
	const source = `
const agents = ['Trace ownership.', 'Suggest a test.'].map(prompt => ({agent: 'developer', prompt}));
export default {agents, tools: ['board_post', {
  name: 'bump', description: 'Increment a shared counter.',
  parameters: {type: 'object', properties: {}},
  execute(args, ctx) { ctx.state.n = (ctx.state.n || 0) + 1; return {n: ctx.state.n}; },
}]};`
	raw, err := json.Marshal(map[string]any{"source": source, "model": "openai:default", "label": "Counter", "concurrency": 2, "max_turns": 3})
	must.NoErr(t, err)
	plan, opts, err := ParseCodeMode(t.Context(), raw)
	must.NoErr(t, err)
	wantOptions := CodeOptions{Label: "Counter", Concurrency: 2, MaxTurns: 3}
	wantMembers := []Member{
		{ID: "w01", Agent: "developer", Model: "openai:default", Prompt: "Trace ownership."},
		{ID: "w02", Agent: "developer", Model: "openai:default", Prompt: "Suggest a test."},
	}
	wantTools := []Definition{{Name: "board_post"}, {
		Name:        "bump",
		Description: "Increment a shared counter.",
		Parameters:  map[string]any{"type": "object", "properties": map[string]any{}},
	}}
	if plan.Source != source || opts != wantOptions || !reflect.DeepEqual(plan.Members, wantMembers) || !reflect.DeepEqual(plan.Tools, wantTools) {
		t.Errorf("source retained=%t, options=%+v, members=%+v, tools=%+v; want original source, %+v, %+v, %+v", plan.Source == source, opts, plan.Members, plan.Tools, wantOptions, wantMembers, wantTools)
	}
}

func TestParseCodeModeRejectsInvalidInputs(t *testing.T) {
	const assignment = `{"agent":"developer","prompt":"Suggest a test."}`
	const data = `"agents":[` + assignment + `]`
	const source = `"source":"export default {agents:[{agent:'developer',prompt:'Suggest a test.'}]}"`
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"missing roster", `{}`},
		{"empty roster", `{"agents":[]}`},
		{"null root", `null`},
		{"array root", `[]`},
		{"trailing JSON", `{` + data + `} {}`},
		{"unknown option", `{` + data + `,"extra":false}`},
		{"incorrect case", `{` + data + `,"Model":"openai:default"}`},
		{"duplicate option", `{` + data + `,"label":"one","label":"two"}`},
		{"file", `{` + data + `,"file":"swarm.js"}`},
		{"path", `{` + data + `,"path":"swarm.js"}`},
		{"config", `{` + data + `,"config":"swarm.yaml"}`},
		{"read permission", `{` + data + `,"read_dirs":["."]}`},
		{"write permission", `{` + data + `,"write_dirs":["."]}`},
		{"assignment permission", `{"agents":[{"agent":"developer","prompt":"Suggest a test.","permissions":{}}]}`},
		{"assignment unknown field", `{"agents":[{"agent":"developer","prompt":"Suggest a test.","label":"x"}]}`},
		{"assignment duplicate field", `{"agents":[{"agent":"developer","agent":"codebase","prompt":"Suggest a test."}]}`},
		{"assignment path", `{"agents":[{"agent":"../developer","prompt":"Suggest a test."}]}`},
		{"assignment blank prompt", `{"agents":[{"agent":"developer","prompt":" "}]}`},
		{"source with agents", `{` + source + `,` + data + `}`},
		{"source with empty agents", `{` + source + `,"agents":[]}`},
		{"source with empty tools", `{` + source + `,"tools":[]}`},
		{"source is not a file", `{"source":"swarm.js"}`},
		{"source requests permissions", `{"source":"export default {agents:[{agent:'developer',prompt:'Suggest a test.'}],read_dirs:['.']}"}`},
		{"null source", `{"source":null}`},
		{"null model", `{` + data + `,"model":null}`},
		{"null tools", `{` + data + `,"tools":null}`},
		{"unknown data tool", `{` + data + `,"tools":["read_file"]}`},
		{"duplicate data tool", `{` + data + `,"tools":["board_read","board_read"]}`},
		{"data tool descriptor", `{` + data + `,"tools":[{"name":"bump","description":"Increment"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ParseCodeMode(t.Context(), json.RawMessage(tc.raw)); err == nil {
				t.Fatal("ParseCodeMode accepted invalid input")
			}
		})
	}
}

func TestParseCodeModeLimits(t *testing.T) {
	const assignment = `{"agent":"developer","prompt":"Suggest a test."}`
	const counted = `{"agent":"developer","prompt":"Suggest a test.","count":`
	for _, tc := range []struct {
		name string
		raw  string
	}{
		{"zero count", `{"agents":[` + counted + `0}]}`},
		{"negative count", `{"agents":[` + counted + `-1}]}`},
		{"fractional count", `{"agents":[` + counted + `1.5}]}`},
		{"null count", `{"agents":[` + counted + `null}]}`},
		{"count over limit", `{"agents":[` + counted + `129}]}`},
		{"combined count over limit", `{"agents":[` + counted + `128},` + assignment + `]}`},
		{"negative concurrency", `{"agents":[` + assignment + `],"concurrency":-1}`},
		{"concurrency over limit", `{"agents":[` + assignment + `],"concurrency":129}`},
		{"fractional concurrency", `{"agents":[` + assignment + `],"concurrency":1.5}`},
		{"negative max turns", `{"agents":[` + assignment + `],"max_turns":-1}`},
		{"fractional max turns", `{"agents":[` + assignment + `],"max_turns":1.5}`},
		{"max turns overflow", `{"agents":[` + assignment + `],"max_turns":9223372036854775808}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := ParseCodeMode(t.Context(), json.RawMessage(tc.raw)); err == nil {
				t.Fatal("ParseCodeMode accepted invalid numeric value")
			}
		})
	}
	plan, opts, err := ParseCodeMode(t.Context(), json.RawMessage(`{"agents":[`+counted+`128}],"concurrency":128}`))
	must.NoErr(t, err)
	if len(plan.Members) != 128 || opts.Concurrency != 128 {
		t.Fatalf("got %d members, concurrency %d; want 128 of each", len(plan.Members), opts.Concurrency)
	}
	if plan.Members[127].ID != "w128" {
		t.Errorf("last member ID = %q, want w128", plan.Members[127].ID)
	}
}

func TestParseCodeModeSourceCannotImport(t *testing.T) {
	const manifest = `export default {agents:[{agent:'developer',prompt:'Suggest a test.'}]};`
	for _, tc := range []struct {
		name, prefix, specifier string
	}{
		{"static relative import", `import './other.js';`, "./other.js"},
		{"dynamic built-in import", `await import('node:fs');`, "node:fs"},
		{"private module self import", `import 'swarm:manifest';`, "swarm:manifest"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(map[string]string{"source": tc.prefix + manifest})
			must.NoErr(t, err)
			if _, _, err := ParseCodeMode(t.Context(), raw); err == nil {
				t.Errorf("ParseCodeMode accepted import of %q", tc.specifier)
			}
		})
	}
}
