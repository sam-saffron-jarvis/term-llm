package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestExecuteConcurrency(t *testing.T) {
	const count = 30
	plan := Plan{Tools: []Definition{}}
	agents := [...]string{"developer", "codebase"}
	for i := 1; i <= count; i++ {
		plan.Members = append(plan.Members, Member{
			ID:     fmt.Sprintf("w%02d", i),
			Agent:  agents[(i-1)%len(agents)],
			Prompt: fmt.Sprintf("task %d", i),
		})
	}
	for _, tc := range []struct {
		name        string
		concurrency int
		wantActive  int
	}{
		{"default all", 0, count},
		{"bounded", 7, 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				checkExecuteConcurrency(t, plan, tc.concurrency, tc.wantActive)
			})
		})
	}
}

func checkExecuteConcurrency(t *testing.T, plan Plan, concurrency, wantActive int) {
	t.Helper()
	release := make(chan struct{})
	defer close(release)
	var active atomic.Int32
	var exceeded atomic.Bool
	worker := func(_ context.Context, m Member, _ string, _ []core.Tool) Result {
		if int(active.Add(1)) > wantActive {
			exceeded.Store(true)
		}
		defer active.Add(-1)
		<-release
		return Result{ID: "wrong-id", Agent: "wrong-agent", Output: m.Prompt, Model: "resolved-model", Provider: "provider"}
	}

	done := make(chan error, 1)
	var results []Result
	go func() {
		done <- Execute(context.Background(), plan, concurrency, worker, func(result Result) error {
			results = append(results, result)
			return nil
		})
	}()

	// Every started worker parks until explicitly released. At quiescence,
	// both a serialized dispatcher and one ignoring the limit are observable.
	for remaining := len(plan.Members); remaining > 0; {
		synctest.Wait()
		batch := min(remaining, wantActive)
		if got := int(active.Load()); got != batch {
			t.Fatalf("with %d members remaining, %d workers at barrier, want %d", remaining, got, batch)
		}
		for range batch {
			release <- struct{}{}
		}
		remaining -= batch
	}
	must.NoErr(t, <-done, "Execute")
	if exceeded.Load() {
		t.Fatalf("Execute exceeded %d active workers", wantActive)
	}
	checkExecuteAttribution(t, plan, results)
}

func checkExecuteAttribution(t *testing.T, plan Plan, results []Result) {
	t.Helper()
	want := make(map[string]Result, len(plan.Members))
	for _, m := range plan.Members {
		want[m.ID] = Result{ID: m.ID, Agent: m.Agent, Output: m.Prompt, Model: "resolved-model", Provider: "provider"}
	}
	for _, got := range results {
		if expected, ok := want[got.ID]; !ok || got != expected {
			t.Fatalf("unexpected or duplicate result: %+v (expected %+v)", got, expected)
		}
		delete(want, got.ID)
	}
	if len(want) != 0 {
		t.Fatalf("missing member results: %v", want)
	}
}

func TestExecuteWorkersShareBoard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		plan := Plan{
			Members: []Member{
				{ID: "w01", Agent: "developer", Prompt: "Post a handoff"},
				{ID: "w02", Agent: "codebase", Prompt: "Read the handoff"},
			},
			Tools: []Definition{{Name: "board_post"}, {Name: "board_read"}},
		}
		posted := make(chan struct{})
		worker := func(ctx context.Context, m Member, _ string, tools []core.Tool) Result {
			if m.ID == "w01" {
				defer close(posted)
				return callExecuteTestTool(ctx, tools, "board_post", `{"message":"handoff ready"}`)
			}
			<-posted
			return callExecuteTestTool(ctx, tools, "board_read", `{}`)
		}

		results := make(map[string]Result)
		err := Execute(context.Background(), plan, 0, worker, func(result Result) error {
			results[result.ID] = result
			return nil
		})
		if err != nil {
			t.Fatalf("Execute: %v (results: %+v)", err, results)
		}
		var page Page
		must.NoErr(t, json.Unmarshal([]byte(results["w02"].Output), &page))
		if !slices.ContainsFunc(page.Posts, func(p Post) bool {
			return p.From == "w01" && p.Message == "handoff ready"
		}) {
			t.Fatalf("reader did not see the poster's attributed message: %+v", page)
		}
	})
}

func callExecuteTestTool(ctx context.Context, tools []core.Tool, name, args string) Result {
	for _, tool := range tools {
		if tool.Spec().Name != name {
			continue
		}
		out, err := tool.Execute(ctx, json.RawMessage(args))
		if err != nil {
			return Result{Error: fmt.Sprintf("%s: %v", name, err)}
		}
		if out.IsError {
			return Result{Error: fmt.Sprintf("%s: %s", name, out.Content)}
		}
		return Result{Output: out.Content}
	}
	return Result{Error: fmt.Sprintf("missing injected %s", name)}
}
