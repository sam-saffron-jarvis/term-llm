//go:build !js

package swarm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestJSToolSharesStateAcrossMembers(t *testing.T) {
	const source = `export default {
  agents: [{agent: "developer", count: 2, prompt: "Bump the counter."}],
  tools: [{
    name: "bump", description: "Increment the shared counter.",
    parameters: {type: "object", properties: {id: {type: "string"}, fail: {type: "boolean"}}},
    execute(args, ctx) {
      ctx.state.n = (ctx.state.n || 0) + 1;
      if (args.fail) throw new Error("abort increment");
      return {n: ctx.state.n, by: ctx.id};
    }
  }]
};`
	path := filepath.Join(t.TempDir(), "swarm.js")
	must.NoErr(t, os.WriteFile(path, []byte(source), 0o600))
	ctx := t.Context()
	plan, err := BuildPlan(ctx, Options{File: path})
	must.NoErr(t, err)
	if len(plan.Members) != 2 {
		t.Fatalf("got %d members, want 2", len(plan.Members))
	}

	env := &Env{Board: NewBoard(), JS: newJSTools(plan.Source)}
	var tools []core.Tool
	for _, member := range plan.Members {
		selected := env.toolsFor(member, plan.Tools)
		if len(selected) != 1 || selected[0].Spec().Name != "bump" {
			t.Fatalf("tools for %s = %v, want just bump", member.ID, selected)
		}
		tools = append(tools, selected[0])
	}

	type increment struct {
		N  int    `json:"n"`
		By string `json:"by"`
	}
	bump := func(tool core.Tool, id string) int {
		out, err := tool.Execute(ctx, json.RawMessage(`{"id":"not-the-member"}`))
		if err != nil || out.IsError {
			t.Errorf("bump for %s failed: %v (%s)", id, err, out.Content)
			return 0
		}
		var got increment
		if err := json.Unmarshal([]byte(out.Content), &got); err != nil {
			t.Errorf("decode bump output %q: %v", out.Content, err)
			return 0
		}
		if got.By != id {
			t.Errorf("bump attributed to %q, want %q", got.By, id)
		}
		return got.N
	}

	if _, err := tools[0].Execute(ctx, json.RawMessage(`{"fail":123}`)); err == nil {
		t.Fatal("invalid argument type reached custom tool")
	}
	if n := bump(tools[0], plan.Members[0].ID); n != 1 {
		t.Fatalf("first bump = %d, want 1", n)
	}
	out, err := tools[0].Execute(ctx, json.RawMessage(`{"id":"not-the-member","fail":true}`))
	if err == nil && !out.IsError {
		t.Fatal("bump that threw after mutating state did not fail")
	}

	start := make(chan struct{})
	counts := make(chan int, len(tools))
	for i, tool := range tools {
		go func() {
			<-start
			counts <- bump(tool, plan.Members[i].ID)
		}()
	}
	close(start)
	a, b := <-counts, <-counts
	if min(a, b) != 2 || max(a, b) != 3 {
		t.Errorf("counter results after failed call = %d, %d; want 2 and 3 in either order", a, b)
	}
}
