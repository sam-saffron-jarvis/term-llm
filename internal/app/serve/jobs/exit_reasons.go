package jobs

import corejobs "github.com/term-llm/term-llm/internal/jobs"

const (
	exitReasonTimeout    = corejobs.ExitReasonTimeout
	exitReasonCancelled  = corejobs.ExitReasonCancelled
	exitReasonWorkerLost = corejobs.ExitReasonWorkerLost
)
