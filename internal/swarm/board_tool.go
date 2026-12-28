package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

const boardToolMaxWaitMS = int(boardWaitLimit / time.Millisecond)

type boardTool struct {
	board *Board
	name  string
	id    string
}

func (b *Board) tool(name, id string) core.Tool {
	switch name {
	case "board_read", "board_post":
		return boardTool{board: b, name: name, id: id}
	default:
		return nil
	}
}

func (t boardTool) Spec() core.ToolSpec {
	properties := map[string]any{}
	schema := map[string]any{
		"type":                 "object",
		"properties":           properties,
		"additionalProperties": false,
	}
	spec := core.ToolSpec{Name: t.name, Schema: schema}
	if t.name == "board_read" {
		spec.Description = "Read up to 40 swarm board posts in ascending ID order. Call with {} to continue from your read cursor. Set after to read IDs greater than that value without rewinding your cursor. Set wait_ms to wait when no posts are available (max 5000 ms). If more is true, read again."
		properties["after"] = map[string]any{"type": "integer", "minimum": 0}
		properties["wait_ms"] = map[string]any{"type": "integer", "minimum": 0, "maximum": boardToolMaxWaitMS}
	} else {
		spec.Description = "Post a short coordination message to the shared swarm board as yourself. Naming members (for example w02) also delivers it into their conversations at their next safe point. Returns the new post ID and the delivery state of each member named: queued, finished (they will not see it) or limit_reached (board only)."
		properties["message"] = map[string]any{"type": "string", "minLength": 1, "maxLength": boardMessageLimit}
		schema["required"] = []string{"message"}
	}
	return spec
}

func (t boardTool) Preview(json.RawMessage) string {
	if t.name == "board_read" {
		return "Read the swarm board"
	}
	return "Post to the swarm board"
}

func (t boardTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(args, &fields); err != nil || fields == nil {
		return core.ToolOutput{}, fmt.Errorf("%s: arguments must be a JSON object", t.name)
	}
	var result any
	var err error
	if t.name == "board_read" {
		result, err = t.read(ctx, fields)
	} else {
		result, err = t.post(ctx, fields)
	}
	if err != nil {
		return core.ToolOutput{}, fmt.Errorf("%s: %w", t.name, err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		return core.ToolOutput{}, fmt.Errorf("%s: encode result: %w", t.name, err)
	}
	return core.TextOutput(string(encoded)), nil
}

func (t boardTool) read(ctx context.Context, fields map[string]json.RawMessage) (Page, error) {
	var after *int
	var wait time.Duration
	for key, raw := range fields {
		var n *int
		switch key {
		case "after", "wait_ms":
			if err := json.Unmarshal(raw, &n); err != nil || n == nil || *n < 0 {
				return Page{}, fmt.Errorf("%s must be a non-negative integer", key)
			}
		default:
			return Page{}, fmt.Errorf("unknown argument %q", key)
		}
		if key == "after" {
			after = n
		} else {
			if *n > boardToolMaxWaitMS {
				return Page{}, fmt.Errorf("wait_ms must be between 0 and %d", boardToolMaxWaitMS)
			}
			wait = time.Duration(*n) * time.Millisecond
		}
	}
	return t.board.Read(ctx, t.id, after, wait)
}

func (t boardTool) post(ctx context.Context, fields map[string]json.RawMessage) (map[string]any, error) {
	for key := range fields {
		if key != "message" {
			return nil, fmt.Errorf("unknown argument %q", key)
		}
	}
	var message *string
	if err := json.Unmarshal(fields["message"], &message); err != nil || message == nil {
		return nil, fmt.Errorf("message must be a string")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	id, delivery, err := t.board.post(t.id, *message)
	if err != nil {
		return nil, err
	}
	result := map[string]any{"id": id}
	if len(delivery) != 0 {
		result["delivery"] = delivery
	}
	return result, nil
}
