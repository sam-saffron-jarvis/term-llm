package swarm

import (
	"reflect"
	"testing"
)

func TestValidateSwarmTools(t *testing.T) {
	boardRead := Definition{Name: "board_read"}
	boardPost := Definition{Name: "board_post"}
	custom := Definition{
		Name:        "bump",
		Description: "Increment the shared counter.",
		Parameters:  map[string]any{"type": "object"},
	}
	tests := []struct {
		name    string
		defs    []Definition
		wantErr bool
	}{
		{name: "nil"},
		{name: "empty", defs: []Definition{}},
		{name: "mixed", defs: []Definition{boardPost, custom, boardRead}},
		{name: "empty name", defs: []Definition{{Description: custom.Description, Parameters: custom.Parameters}}, wantErr: true},
		{name: "invalid name", defs: []Definition{{Name: "not a tool", Description: custom.Description, Parameters: custom.Parameters}}, wantErr: true},
		{name: "duplicate builtin", defs: []Definition{boardRead, boardPost, boardRead}, wantErr: true},
		{name: "duplicate custom", defs: []Definition{custom, boardPost, custom}, wantErr: true},
		{name: "unknown builtin", defs: []Definition{{Name: "not_builtin"}}, wantErr: true},
		{name: "reserved read name", defs: []Definition{{Name: boardRead.Name, Description: custom.Description, Parameters: custom.Parameters}}, wantErr: true},
		{name: "reserved post name", defs: []Definition{{Name: boardPost.Name, Description: custom.Description, Parameters: custom.Parameters}}, wantErr: true},
		{name: "missing description", defs: []Definition{{Name: custom.Name, Parameters: custom.Parameters}}, wantErr: true},
		{name: "blank description", defs: []Definition{{Name: custom.Name, Description: " \t", Parameters: custom.Parameters}}, wantErr: true},
		{name: "missing schema", defs: []Definition{{Name: custom.Name, Description: custom.Description}}, wantErr: true},
		{name: "missing schema type", defs: []Definition{{Name: custom.Name, Description: custom.Description, Parameters: map[string]any{}}}, wantErr: true},
		{name: "non-object schema", defs: []Definition{{Name: custom.Name, Description: custom.Description, Parameters: map[string]any{"type": "string"}}}, wantErr: true},
		{name: "invalid schema properties", defs: []Definition{{
			Name: custom.Name, Description: custom.Description,
			Parameters: map[string]any{"type": "object", "properties": "not an object"},
		}}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateTools(tt.defs); (err != nil) != tt.wantErr {
				t.Fatalf("validateTools(%#v) error = %v, want error: %t", tt.defs, err, tt.wantErr)
			}
		})
	}
}

func TestSwarmToolsForMixedDefinitions(t *testing.T) {
	custom := Definition{
		Name:        "bump",
		Description: "Increment by the requested amount.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"amount": map[string]any{"type": "integer"},
			},
		},
	}
	defs := []Definition{{Name: "board_post"}, custom, {Name: "board_read"}}
	if err := validateTools(defs); err != nil {
		t.Fatalf("validateTools rejected mixed definitions: %v", err)
	}
	// Dispatch only inspects tool specs; JavaScript execution is tested separately.
	env := &Env{Board: NewBoard(), JS: newJSTools(`export default {}`)}
	tools := env.toolsFor(Member{ID: "w01"}, defs)
	if len(tools) != len(defs) {
		t.Fatalf("toolsFor returned %d tools, want %d", len(tools), len(defs))
	}
	for i, tool := range tools {
		if tool == nil || tool.Spec().Name != defs[i].Name {
			t.Fatalf("tool %d = %v, want a tool named %q", i, tool, defs[i].Name)
		}
	}
	spec := tools[1].Spec()
	if spec.Description != custom.Description || !reflect.DeepEqual(spec.Schema, custom.Parameters) {
		t.Fatalf("custom tool description/schema = %q/%#v, want %q/%#v", spec.Description, spec.Schema, custom.Description, custom.Parameters)
	}
}
