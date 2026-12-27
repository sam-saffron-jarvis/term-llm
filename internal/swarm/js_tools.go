package swarm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/schema"
)

// JSTools holds the shared, in-memory state for one swarm invocation.
type JSTools struct {
	source string
	gate   chan struct{} // serializes cells while allowing queued calls to cancel
	state  json.RawMessage
}

func newJSTools(source string) *JSTools {
	return &JSTools{source: source, gate: make(chan struct{}, 1)}
}

func (j *JSTools) tool(def Definition, id string) core.Tool {
	validator, _ := schema.NewOutputValidator(def.Parameters) // Plan validation already checked this schema.
	return &jsTool{js: j, def: def, id: id, validator: validator}
}

type jsTool struct {
	validator *schema.OutputValidator
	js        *JSTools
	def       Definition
	id        string
}

func (t *jsTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.def.Name, Description: t.def.Description, Schema: t.def.Parameters}
}

func (t *jsTool) Preview(json.RawMessage) string { return "" }

func (t *jsTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	args = bytes.TrimSpace(args)
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	if _, err := t.validator.CheckObject(args); err != nil {
		return core.ToolOutput{}, fmt.Errorf("swarm tool %q arguments: %w", t.def.Name, err)
	}

	name, _ := json.Marshal(t.def.Name)
	id, _ := json.Marshal(t.id)
	// Parse quoted JSON data rather than treating the arguments as a JS object
	// literal, which would give keys such as __proto__ different semantics.
	input, _ := json.Marshal(string(args))
	body := fmt.Sprintf(`
const tool = spec.tools.find(entry => entry && typeof entry === "object" && entry.name === %s);
if (!tool || typeof tool.execute !== "function") throw new Error("missing swarm tool execute function");
const ctx = {id: %s, state: load("swarm_tool_state") ?? {}};
const value = await tool.execute(JSON.parse(%s), ctx);
store("swarm_tool_state", ctx.state);
return value;
`, name, id, input)
	return t.js.execute(ctx, body)
}

func (j *JSTools) execute(ctx context.Context, body string) (core.ToolOutput, error) {
	select {
	case j.gate <- struct{}{}:
		defer func() { <-j.gate }()
	case <-ctx.Done():
		return core.ToolOutput{}, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	result, err := evalCell(ctx, j.source, body, j.state)
	if err != nil {
		return core.ToolOutput{}, fmt.Errorf("execute swarm JavaScript tool: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return core.ToolOutput{}, err
	}
	j.state = result.State
	return core.TextOutput(string(result.Value)), nil
}
