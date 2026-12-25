package serve

import (
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/jobs"
)

const exitReasonNatural = jobs.ExitReasonNatural

const exitReasonTimeout = jobs.ExitReasonTimeout

const exitReasonCancelled = jobs.ExitReasonCancelled

const exitReasonException = jobs.ExitReasonException

type jobsV2RunnerType = servejobs.RunnerType
type jobsV2RunStatus = servejobs.RunStatus
type jobsV2Job = servejobs.Job
type jobsV2RunEvent = servejobs.RunEvent
type jobsV2RunResult = servejobs.RunResult
type jobsV2RunDoneNotifier = servejobs.RunDoneNotifier
type jobsV2Runner = servejobs.Runner
type jobsV2Run = servejobs.Run
type jobsV2Manager = servejobs.Manager

const jobsV2RunnerLLM = servejobs.RunnerLLM
const jobsV2RunnerProgram = servejobs.RunnerProgram
const jobsV2TriggerManual = servejobs.TriggerManual
const jobsV2TriggerOnce = servejobs.TriggerOnce
const jobsV2TriggerCron = servejobs.TriggerCron
const jobsV2RunQueued = servejobs.RunQueued
const jobsV2RunClaimed = servejobs.RunClaimed
const jobsV2RunRunning = servejobs.RunRunning
const jobsV2RunSucceeded = servejobs.RunSucceeded
const jobsV2RunFailed = servejobs.RunFailed
const jobsV2RunCancelled = servejobs.RunCancelled
const jobsV2RunTimedOut = servejobs.RunTimedOut

type progressWriter = servejobs.ProgressWriter
