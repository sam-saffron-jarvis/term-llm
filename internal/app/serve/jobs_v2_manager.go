package serve

import (
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
)

func newJobsV2ManagerWithNotifier(dbPath string, workers int, llmExec servejobs.LLMExecutor, notifyDone jobsV2RunDoneNotifier) (*jobsV2Manager, error) {
	return servejobs.NewManager(dbPath, workers, map[jobsV2RunnerType]jobsV2Runner{
		jobsV2RunnerProgram: &servejobs.ProgramRunner{},
		jobsV2RunnerLLM:     servejobs.NewLLMRunner(llmExec, jobsLLMHost{}),
	}, notifyDone)
}
