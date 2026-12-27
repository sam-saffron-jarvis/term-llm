//go:build !js

package serve

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/swarm"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCodeModeSwarmNativeChild(t *testing.T) {
	f := newChildRunFixtureWithTools(t, true, "spawn_agent,spawn_script")
	f.srv.responseRuns = newServeResponseRunManager()
	t.Cleanup(f.srv.responseRuns.Close)
	provider := mockprovider.NewMockProvider("debug").AddToolCall("post", "board_post", map[string]any{"message": "ready"}).AddTextResponse("finished")
	f.env.runtime.spawnRunner.SetChildRunObserver(&childAskUserToolObserver{host: f.srv.ensureChildRuns(), providers: map[string]*mockprovider.MockProvider{"inspect": provider}})
	eng := f.env.Engine()
	result, err := eng.ExecCodeMode(f.ctx, `return await swarm.run({agents:[{agent:'drill-child',prompt:'inspect'}],max_turns:99})`, 10*time.Second, 0)
	must.NoErr(t, err)
	var output strings.Builder
	for {
		for _, part := range result.Parts {
			output.WriteString(part.Text)
		}
		if result.Status != "yielded" && result.Status != "running" {
			break
		}
		result, err = eng.WaitCodeMode(f.ctx, result.CellID, 10*time.Second, 0)
		must.NoErr(t, err)
	}
	if result.Status != "completed" {
		t.Fatalf("cell failed: %+v", result)
	}
	var receipt struct{ Members []swarm.Result }
	must.NoErr(t, json.Unmarshal([]byte(output.String()), &receipt))
	if len(receipt.Members) != 1 || receipt.Members[0].Output != "finished" {
		t.Fatalf("receipt: %s", output.String())
	}
	id := receipt.Members[0].AgentID
	child, err := f.store.Get(f.ctx, id)
	must.NoErr(t, err)
	if !sessionIsDelegatedChild(child) || child.ParentID != f.parent.ID || child.Status != session.StatusComplete {
		t.Fatalf("not a completed native child: %+v", child)
	}
	rec, err := f.store.(session.AgentRunStore).GetAgentRun(f.ctx, id)
	must.NoErr(t, err)
	if rec.CollectedAt.IsZero() || rec.TurnsGranted != 4 {
		t.Fatalf("collected=%v grant=%d", rec.CollectedAt, rec.TurnsGranted)
	}
	requests := provider.RecordedRequests()
	if len(requests) != 2 || countSwarmToolSpecs(requests[0].Tools, "board_post") != 1 || countSwarmToolSpecs(requests[0].Tools, "spawn_agent") != 0 {
		t.Fatalf("unexpected child requests: %d", len(requests))
	}
}
