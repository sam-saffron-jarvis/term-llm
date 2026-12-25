package serve

import (
	"context"
	"encoding/json"
	"testing"

	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

func TestJobsV2LLMRunnerHubDelegationContext(t *testing.T) {
	got := "unset"
	runner := servejobs.NewLLMRunner(func(ctx context.Context, cfg servejobs.LLMConfig, onEvent func(core.Event)) (servejobs.LLMExecResult, error) {
		got = tools.HubDelegationIDFromContext(ctx)
		return servejobs.LLMExecResult{}, nil
	}, jobsLLMHost{})
	job := jobsV2Job{
		RunnerConfig: json.RawMessage(`{"agent_name":"developer","instructions":"x","cwd":"/tmp"}`),
		Labels:       json.RawMessage(`{"hub_delegation":{"id":"dlg_label"}}`),
	}
	must.NoErr(t, must.ErrOf(runner.Run(context.Background(), job, nil)), "Run")
	if got != "dlg_label" {
		t.Fatalf("delegation id in tool context = %q, want dlg_label", got)
	}

	job.Labels = nil
	must.NoErr(t, must.ErrOf(runner.Run(context.Background(), job, nil)), "Run without labels")
	if got != "" {
		t.Fatalf("delegation id without labels = %q, want empty", got)
	}
}
