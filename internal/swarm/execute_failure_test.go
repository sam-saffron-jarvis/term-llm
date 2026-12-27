package swarm

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func executeFailurePlan() Plan {
	return Plan{Members: []Member{
		{ID: "w01", Agent: "developer", Prompt: "first"},
		{ID: "w02", Agent: "codebase", Prompt: "second"},
		{ID: "w03", Agent: "developer", Prompt: "third"},
	}}
}

func executeResultsByID(t *testing.T, plan Plan, results []Result) map[string]Result {
	t.Helper()
	if len(results) != len(plan.Members) {
		t.Fatalf("emitted %d results, want %d: %+v", len(results), len(plan.Members), results)
	}
	byID := make(map[string]Result, len(results))
	for _, result := range results {
		if _, exists := byID[result.ID]; exists {
			t.Fatalf("duplicate result for %q", result.ID)
		}
		byID[result.ID] = result
	}
	for _, member := range plan.Members {
		result, ok := byID[member.ID]
		if !ok || result.Agent != member.Agent {
			t.Fatalf("expected result for %s (%s), got %+v", member.ID, member.Agent, result)
		}
	}
	return byID
}

func TestExecuteWorkerFailureKeepsOtherResults(t *testing.T) {
	plan := executeFailurePlan()
	var calls atomic.Int32
	worker := func(_ context.Context, member Member, _ string, _ []core.Tool) Result {
		calls.Add(1)
		if member.ID == "w01" {
			return Result{Error: "worker failed"}
		}
		return Result{Output: "completed " + member.ID}
	}
	var results []Result
	err := Execute(t.Context(), plan, 1, worker, func(result Result) error {
		results = append(results, result)
		return nil
	})
	if err == nil {
		t.Fatal("Execute succeeded despite a worker failure")
	}
	if got := calls.Load(); got != int32(len(plan.Members)) {
		t.Errorf("worker called %d times, want %d", got, len(plan.Members))
	}
	byID := executeResultsByID(t, plan, results)
	if got := byID["w01"].Error; got != "worker failed" {
		t.Errorf("w01 error = %q, want worker failure", got)
	}
	for _, id := range []string{"w02", "w03"} {
		if got := byID[id]; got.Error != "" || got.Output != "completed "+id {
			t.Errorf("%s result lost or replaced: %+v", id, got)
		}
	}
}

func TestExecuteCancellationEmitsEveryMember(t *testing.T) {
	for _, tc := range []struct {
		name      string
		wantCalls int32
	}{
		{name: "before entry", wantCalls: 0},
		{name: "during work", wantCalls: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.wantCalls == 0 {
				cancel()
			}
			plan := executeFailurePlan()
			var calls atomic.Int32
			var observedCancellation atomic.Bool
			worker := func(workerCtx context.Context, _ Member, _ string, _ []core.Tool) Result {
				calls.Add(1)
				cancel()
				if errors.Is(workerCtx.Err(), context.Canceled) {
					observedCancellation.Store(true)
					return Result{Error: context.Canceled.Error()}
				}
				return Result{Output: "worker never received cancellation"}
			}
			var results []Result
			err := Execute(ctx, plan, 1, worker, func(result Result) error {
				results = append(results, result)
				return nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Execute error = %v, want context.Canceled", err)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("worker called %d times, want %d", got, tc.wantCalls)
			}
			if tc.wantCalls > 0 && !observedCancellation.Load() {
				t.Error("cancellation did not reach the worker context")
			}
			for id, result := range executeResultsByID(t, plan, results) {
				if result.Error == "" {
					t.Errorf("%s emitted without an error after cancellation: %+v", id, result)
				}
			}
		})
	}
}

func TestExecuteStopsEmissionOnWriterError(t *testing.T) {
	writeErr := errors.New("results writer failed")
	worker := func(context.Context, Member, string, []core.Tool) Result {
		return Result{Output: "completed"}
	}
	writes := 0
	err := Execute(t.Context(), executeFailurePlan(), 1, worker, func(Result) error {
		writes++
		return writeErr
	})
	if !errors.Is(err, writeErr) {
		t.Errorf("Execute error = %v, want %v", err, writeErr)
	}
	if writes != 1 {
		t.Errorf("emit called %d times, want 1", writes)
	}
}
