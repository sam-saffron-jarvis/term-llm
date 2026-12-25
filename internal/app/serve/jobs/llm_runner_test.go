package jobs

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type testRunnerHost struct{}

func (testRunnerHost) JobSessionName(Job) string              { return "" }
func (testRunnerHost) JobDelegationID(json.RawMessage) string { return "" }

func TestJobsV2LLMRunnerAccumulatesStreamingDeltas(t *testing.T) {
	runner := &LLMRunner{host: testRunnerHost{}, exec: func(ctx context.Context, cfg LLMConfig, onEvent func(core.Event)) (LLMExecResult, error) {
		onEvent(core.Event{Type: core.EventReasoningDelta, Text: "thinking"})
		onEvent(core.Event{Type: core.EventTextDelta, Text: "hel"})
		onEvent(core.Event{Type: core.EventTextDelta, Text: "lo"})
		onEvent(core.Event{Type: core.EventUsage, Use: &core.Usage{InputTokens: 3, OutputTokens: 5}})
		return LLMExecResult{}, nil
	}}
	job := Job{RunnerConfig: json.RawMessage(`{"agent_name":"test","instructions":"say hello","cwd":"."}`)}

	var flushes []string
	res, err := runner.Run(context.Background(), job, func(eventType, message string, data any) {
		if eventType == "response_flush" {
			flushes = append(flushes, message)
		}
	})
	must.NoErr(t, err, "Run failed")
	if res.Response != "hello" {
		t.Fatalf("Response = %q, want %q", res.Response, "hello")
	}
	if res.Thinking != "thinking" {
		t.Fatalf("Thinking = %q, want %q", res.Thinking, "thinking")
	}
	if len(flushes) != 1 || flushes[0] != "hello" {
		t.Fatalf("response flushes = %#v, want [hello]", flushes)
	}
	if res.TurnCount != 1 || res.InputTokens != 3 || res.OutputTokens != 5 {
		t.Fatalf("usage = turns:%d input:%d output:%d, want turns:1 input:3 output:5", res.TurnCount, res.InputTokens, res.OutputTokens)
	}
}

// TestJobsV2LLMRunnerRequiresCwd asserts an llm job is rejected before execution
// when cwd is missing, so a run never silently inherits the jobs server's working
// directory. The executor must not be invoked.
func TestJobsV2LLMRunnerRequiresCwd(t *testing.T) {
	cases := []struct {
		name   string
		config string
	}{
		{name: "cwd omitted", config: `{"agent_name":"test","instructions":"hi"}`},
		{name: "cwd blank", config: `{"agent_name":"test","instructions":"hi","cwd":"   "}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			runner := &LLMRunner{host: testRunnerHost{}, exec: func(context.Context, LLMConfig, func(core.Event)) (LLMExecResult, error) {
				called = true
				return LLMExecResult{}, nil
			}}
			job := Job{RunnerConfig: json.RawMessage(tc.config)}
			_, err := runner.Run(context.Background(), job, nil)
			if err == nil || !strings.Contains(err.Error(), "cwd is required") {
				t.Fatalf("Run err = %v, want it to mention cwd is required", err)
			}
			if called {
				t.Fatal("executor was invoked despite missing cwd")
			}
		})
	}
}

func BenchmarkJobsV2LLMRunnerTextDeltaAccumulation(b *testing.B) {
	const deltas = 4096
	const delta = "0123456789abcdef"
	wantLen := deltas * len(delta)

	runner := &LLMRunner{host: testRunnerHost{}, exec: func(ctx context.Context, cfg LLMConfig, onEvent func(core.Event)) (LLMExecResult, error) {
		for i := 0; i < deltas; i++ {
			onEvent(core.Event{Type: core.EventTextDelta, Text: delta})
		}
		return LLMExecResult{}, nil
	}}
	job := Job{RunnerConfig: json.RawMessage(`{"agent_name":"bench","instructions":"bench","cwd":"."}`)}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		res, err := runner.Run(context.Background(), job, nil)
		if err != nil {
			b.Fatalf("Run failed: %v", err)
		}
		if len(res.Response) != wantLen {
			b.Fatalf("response length = %d, want %d", len(res.Response), wantLen)
		}
	}
}
