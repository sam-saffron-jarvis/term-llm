package swarm

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBoardToolsJSON(t *testing.T) {
	board := NewBoard()
	post := board.tool("board_post", "w01")
	read := board.tool("board_read", "w02")

	var ack struct {
		ID int `json:"id"`
	}
	decodeBoardToolOutput(t, post, `{"message":"first"}`, &ack)
	if ack.ID != 1 {
		t.Fatalf("post ID = %d, want 1", ack.ID)
	}
	decodeBoardToolOutput(t, post, `{"message":"second"}`, &ack)
	if ack.ID != 2 {
		t.Fatalf("post ID = %d, want 2", ack.ID)
	}

	want := []Post{
		{ID: 1, From: "w01", Message: "first"},
		{ID: 2, From: "w01", Message: "second"},
	}
	checkBoardToolPage(t, read, `{}`, want)
	checkBoardToolPage(t, read, `{"after":1,"wait_ms":0}`, want[1:])
	checkBoardToolPage(t, read, `{}`, nil)
	checkBoardToolPage(t, board.tool("board_read", "w03"), `{}`, want)
}

func TestBoardToolsRejectInvalidArguments(t *testing.T) {
	board := NewBoard()
	for _, tt := range []struct {
		name string
		tool string
		args string
	}{
		{"spoof sender", "board_post", `{"message":"hello","from":"system"}`},
		{"spoof member", "board_read", `{"id":"w02"}`},
		{"missing message", "board_post", `{}`},
		{"blank message", "board_post", `{"message":" \n"}`},
		{"wrong message type", "board_post", `{"message":42}`},
		{"invalid JSON", "board_post", `{"message":`},
		{"trailing JSON", "board_post", `{"message":"hello"}{}`},
		{"unknown read argument", "board_read", `{"limit":10}`},
		{"null arguments", "board_read", `null`},
		{"array arguments", "board_read", `[]`},
		{"null cursor", "board_read", `{"after":null}`},
		{"negative cursor", "board_read", `{"after":-1}`},
		{"fractional cursor", "board_read", `{"after":1.5}`},
		{"string wait", "board_read", `{"wait_ms":"1"}`},
		{"negative wait", "board_read", `{"wait_ms":-1}`},
		{"excessive wait", "board_read", `{"wait_ms":5001}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tool := board.tool(tt.tool, "w01")
			out, err := tool.Execute(t.Context(), json.RawMessage(tt.args))
			if err == nil && !out.IsError {
				t.Fatalf("%s accepted %s: %s", tt.tool, tt.args, out.Content)
			}
		})
	}
	checkBoardToolPage(t, board.tool("board_read", "w02"), `{}`, nil)
}

func TestBoardToolSelection(t *testing.T) {
	env := &Env{Board: NewBoard()}
	for _, tt := range []struct {
		name string
		defs []Definition
		want []string
	}{
		{"none", []Definition{}, nil},
		{"read only", []Definition{{Name: "board_read"}}, []string{"board_read"}},
		{"post only", []Definition{{Name: "board_post"}}, []string{"board_post"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var names []string
			for _, tool := range env.toolsFor(Member{ID: "w01"}, tt.defs) {
				names = append(names, tool.Spec().Name)
			}
			if !slices.Equal(names, tt.want) {
				t.Fatalf("tool names = %v, want %v", names, tt.want)
			}
		})
	}
}

func decodeBoardToolOutput(t *testing.T, tool core.Tool, args string, dst any) {
	t.Helper()
	out, err := tool.Execute(t.Context(), json.RawMessage(args))
	must.NoErr(t, err, tool.Spec().Name)
	if out.IsError {
		t.Fatalf("%s returned an error: %s", tool.Spec().Name, out.Content)
	}
	must.NoErr(t, json.Unmarshal([]byte(out.Content), dst), tool.Spec().Name+" JSON output")
}

func checkBoardToolPage(t *testing.T, tool core.Tool, args string, want []Post) {
	t.Helper()
	var page Page
	decodeBoardToolOutput(t, tool, args, &page)
	if page.More || page.Posts == nil || !slices.Equal(page.Posts, want) {
		t.Fatalf("read %s returned %#v, want posts %v (non-null) and no more", args, page, want)
	}
}
