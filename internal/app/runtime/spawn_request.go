package runtime

import (
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/tools"
)

// SpawnRequest adapts one native agent launch to a host child request.
func SpawnRequest(agentName, prompt string, depth int, callID string, opts tools.SpawnAgentRunOptions) runpkg.ChildRunRequest {
	request := runpkg.ChildRunRequest{
		Kind:           runpkg.ChildRunSpawnAgent,
		RunID:          callID,
		AgentName:      agentName,
		Prompt:         prompt,
		ModelOverride:  opts.ModelOverride,
		BaseDir:        opts.BaseDir,
		ChildSessionID: opts.ChildSessionID,
		Depth:          depth,
		RemainingDepth: opts.RemainingDepth,
	}
	if member := opts.Swarm; member != nil {
		remaining := 0
		request.RemainingDepth = &remaining
		request.DisableDelegation = true
		request.SkipOnComplete = true
		request.HostTools = member.HostTools
		request.SystemSuffix = member.SystemSuffix
		request.MaxTurnsOverride = member.MaxTurns
		request.OnEngineReady = member.Inbox.Attach
	}
	return request
}

// SpawnResult maps the child outcome back to the native lifecycle manager.
func SpawnResult(result runpkg.ChildRunResult) tools.SpawnAgentRunResult {
	return tools.SpawnAgentRunResult{
		Output:                  result.Output,
		SessionID:               result.ChildSessionID,
		Interventions:           result.Interventions,
		InterventionDisposition: result.InterventionDisposition,
		CancelledByUser:         result.CancelledByUser,
	}
}
