package tools

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/swarm"
)

// swarmMemberResult snapshots an entry after done. Unlike the native wait
// receipt, a swarm receipt cannot deliver media, and its text budget is shared
// across the roster. Leave incomplete results available through wait_agent.
func (*SpawnAgentTool) swarmMemberResult(ctx context.Context, e *agentEntry, member swarm.Member, actual swarmMemberIdentity, stage func(func() error)) swarm.Result {
	manager := e.manager
	manager.mu.Lock()
	record := e.record
	hasMedia := len(e.media) > 0 || len(record.Media) > 0
	unsaved := e.terminalUnsaved
	manager.mu.Unlock()

	result := swarm.Result{
		ID: member.ID, Agent: member.Agent, AgentID: record.ID, Handle: record.Handle,
		Provider: actual.provider, Model: cmp.Or(actual.model, record.Model),
		Status: cmp.Or(record.Status, "failed"), Output: record.Output, Error: record.Error,
	}
	uncollected := record.CollectedAt.IsZero()
	result.ResultPending = hasMedia || (uncollected && (unsaved || stage == nil || !agentTerminal(record.Status)))
	if !swarmResultFits(result) {
		result.ResultPending = true
		result.Output = ""
		if !swarmResultFits(result) {
			result.Error = ""
		}
	}
	if result.ResultPending || !uncollected {
		return result
	}

	stage(func() error {
		// The request may be over when the cell settles. Keep context values
		// (notably the enclosing lifecycle collection scope), not cancellation.
		collectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if _, err := manager.collect(collectCtx, record, e); err != nil {
			return fmt.Errorf("collect swarm member %s: %w", record.ID, err)
		}
		manager.releaseCollected(e)
		return nil
	})
	return result
}

func swarmResultFits(result swarm.Result) bool {
	// Avoid encoding arbitrarily large child output just to reject it.
	if len(result.Output)+len(result.Error) > swarm.CodeReceiptMemberMaxBytes {
		return false
	}
	encoded, err := json.Marshal(result)
	return err == nil && len(encoded) <= swarm.CodeReceiptMemberMaxBytes
}
