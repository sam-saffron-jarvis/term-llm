package tools

import (
	"cmp"
	"context"
	"strings"
	"sync"
	"unicode"

	"github.com/term-llm/term-llm/internal/formatutil"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/swarm"
)

type swarmMemberIdentity struct {
	provider string
	model    string
}

func (t *SpawnAgentTool) swarmWorker(opts swarm.CodeOptions, stage func(func() error)) swarm.Worker {
	return func(ctx context.Context, member swarm.Member, suffix string, tools []core.Tool) swarm.Result {
		failure := func(err error) swarm.Result {
			return swarm.Result{ID: member.ID, Agent: member.Agent, Status: "not_started", Error: err.Error()}
		}
		runner, depth, err := t.localSpawnPolicy(member.Agent)
		if err != nil {
			return failure(err)
		}
		baseDir, err := resolveAgentCWD(runner, "")
		if err != nil {
			return failure(err)
		}

		callID := core.NewSyntheticToolCallID()
		executionCallback := SubagentEventCallbackFromContext(ctx)
		var identityMu sync.Mutex
		var identity swarmMemberIdentity
		// Callbacks can overlap; serialize writes to identity. detachInitial
		// below waits for all invocations of this callback before we read it.
		cb := func(eventCallID string, event SubagentEvent) {
			if event.Type == SubagentEventInit && eventCallID == callID {
				identityMu.Lock()
				identity = swarmMemberIdentity{provider: event.Provider, model: event.Model}
				identityMu.Unlock()
			}
			emitExecutionSubagentEvent(executionCallback, callID, eventCallID, event)
		}
		initial := session.AgentRun{
			Label:   cmp.Or(formatutil.SingleLineDisplayLabel(opts.Label), swarmPromptLabel(member.Prompt)),
			Model:   strings.TrimSpace(t.config.AgentModels[member.Agent]),
			BaseDir: baseDir,
		}
		memberCtx := core.ContextWithCallID(ctx, callID)
		bindings := &SwarmMemberOptions{SystemSuffix: suffix, HostTools: tools, MaxTurns: opts.MaxTurns, Inbox: member.Inbox}
		entry, err := t.manager.startWithMember(memberCtx, member.Agent, member.Prompt, member.Model, callID, cb, t.GetEventCallback(), runner, depth+1, false, "", initial, nil, bindings)
		if err != nil {
			return failure(err)
		}
		// The manager binds this generation (including its slot wait) to the
		// swarm context. Observe the actual terminal state even on cancellation.
		<-entry.done
		t.manager.detachInitial(entry)
		return t.swarmMemberResult(ctx, entry, member, identity, stage)
	}
}

func swarmPromptLabel(prompt string) string {
	if strings.ContainsFunc(prompt, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) }) {
		return ""
	}
	return formatutil.SingleLineDisplayLabel(prompt)
}
