package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSwarmMemberResultStagesNativeCollection(t *testing.T) {
	tool := NewSpawnAgentTool(DefaultSpawnConfig(), 0)
	e := &agentEntry{manager: tool.manager, done: make(chan struct{}), record: session.AgentRun{
		ID: "native-id", Handle: "native-handle", RunGeneration: 1, Model: "requested",
		Status: "turn_limit", Output: "partial output", Error: "turn limit reached",
	}}
	close(e.done)
	ctx, scope := WithAgentCollectionScope(context.Background())
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var collect func() error
	result := tool.swarmMemberResult(ctx, e, swarm.Member{ID: "w01", Agent: "developer"}, swarmMemberIdentity{"provider", "actual"}, func(fn func() error) { collect = fn })
	if result.ID != "w01" || result.Agent != "developer" || result.AgentID != e.record.ID || result.Handle != e.record.Handle ||
		result.Status != e.record.Status || result.Output != e.record.Output || result.Error != e.record.Error ||
		result.Provider != "provider" || result.Model != "actual" || result.ResultPending {
		t.Fatalf("unexpected result: %+v", result)
	}
	if collect == nil || len(scope.Provisional()) != 0 || !e.record.CollectedAt.IsZero() {
		t.Fatal("native result must be staged without collecting it")
	}
	cancel()
	must.NoErr(t, collect())
	queued := scope.Provisional()
	if len(queued) != 1 || queued[0].ID != e.record.ID || queued[0].RunGeneration != e.record.RunGeneration || !e.record.CollectedAt.IsZero() {
		t.Fatalf("cell success must preserve enclosing provisional collection: %+v", queued)
	}
}

func TestSwarmMemberResultLeavesIncompleteResultsPending(t *testing.T) {
	tool := NewSpawnAgentTool(DefaultSpawnConfig(), 0)
	for _, tc := range []struct {
		name      string
		output    string
		media     []core.MediaArtifact
		clearText bool
	}{
		{name: "escaped overflow", output: strings.Repeat("\x00", swarm.CodeReceiptMemberMaxBytes/4), clearText: true},
		{name: "media", output: "an image", media: []core.MediaArtifact{{SourcePath: "image.png"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &agentEntry{manager: tool.manager, done: make(chan struct{}), media: tc.media, record: session.AgentRun{
				ID: "native-id", Status: "failed", Output: tc.output, Error: "child failed",
			}}
			close(e.done)
			result := tool.swarmMemberResult(context.Background(), e, swarm.Member{ID: "w01", Agent: "developer"}, swarmMemberIdentity{}, func(func() error) {
				t.Fatal("incomplete result must not be staged for collection")
			})
			wantOutput := tc.output
			if tc.clearText {
				wantOutput = ""
			}
			if !result.ResultPending || result.Status != "failed" || result.Error != "child failed" || result.Output != wantOutput {
				t.Fatalf("unexpected result: %+v", result)
			}
			if e.record.Output != tc.output || len(e.media) != len(tc.media) || !e.record.CollectedAt.IsZero() {
				t.Fatal("native result was changed; wait_agent must still be able to collect it")
			}
		})
	}
}
