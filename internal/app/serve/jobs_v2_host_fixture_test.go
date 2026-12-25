package serve

import (
	"context"
	"testing"
	"time"

	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type jobsV2HostRunnerFunc func(context.Context, jobsV2Job, servejobs.ProgressWriter) (jobsV2RunResult, error)

func (fn jobsV2HostRunnerFunc) Run(ctx context.Context, job jobsV2Job, pw servejobs.ProgressWriter) (jobsV2RunResult, error) {
	return fn(ctx, job, pw)
}

func newJobsV2HostManager(t testing.TB, workers int, runners map[jobsV2RunnerType]jobsV2Runner, notify jobsV2RunDoneNotifier) *jobsV2Manager {
	t.Helper()
	mgr, err := servejobs.NewManager(":memory:", workers, runners, notify)
	must.NoErr(t, err, "jobs.NewManager")
	t.Cleanup(func() {
		if err := mgr.Close(); err != nil {
			t.Errorf("close jobs manager: %v", err)
		}
	})
	return mgr
}

func waitJobsV2HostCompletion[T any](t testing.TB, completions <-chan T) T {
	t.Helper()
	select {
	case completion := <-completions:
		return completion
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for jobs completion")
		var zero T
		return zero
	}
}
