package serve

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/tools"
)

// The acknowledgement is observed on the shared runner event path, with or
// without a Web child-run handle, and fires exactly once.
func TestSteerAgentAcknowledgedFiresOnCommit(t *testing.T) {
	for _, observer := range []bool{true, false} {
		f := newChildRunFixture(t, observer)
		runner := f.env.runtime.spawnRunner
		var mu sync.Mutex
		acked, steered := 0, false
		disposition := ""
		result, err := runner.RunAgentWithCallback(f.ctx, "drill-child", "markdown*1000,markdown*16", 0, "spawn-ack", func(_ string, event tools.SubagentEvent) {
			mu.Lock()
			defer mu.Unlock()
			if steered || event.Type != tools.SubagentEventText {
				return
			}
			runner.enginesMu.Lock()
			child := ""
			for id := range runner.engines {
				child = id
			}
			runner.enginesMu.Unlock()
			if child == "" {
				return
			}
			steered = true
			mu.Unlock()
			_, disposition = runner.SteerAgentAcknowledged(child, "prefer v2,markdown*16", func() {
				mu.Lock()
				acked++
				mu.Unlock()
			})
			mu.Lock()
		})
		must.NoErr(t, err)
		mu.Lock()
		if !steered || acked != 1 || (disposition != tools.InterventionQueued && disposition != tools.InterventionConsumed) {
			t.Fatalf("observer=%v: steered=%v acked=%d disposition=%q result=%+v", observer, steered, acked, disposition, result)
		}
		mu.Unlock()
		runner.enginesMu.Lock()
		pending := runner.steerAcks.Pending()
		runner.enginesMu.Unlock()
		if pending != 0 {
			t.Fatalf("observer=%v: %d acknowledgements retained", observer, pending)
		}
	}
}

func TestSteerAgentAcknowledgedRejectsMissingEngine(t *testing.T) {
	f := newChildRunFixture(t, true)
	runner := f.env.runtime.spawnRunner
	called := false
	if _, disposition := runner.SteerAgentAcknowledged("missing", "focus", func() { called = true }); disposition != tools.InterventionUndelivered || called || runner.steerAcks.Pending() != 0 {
		t.Fatalf("missing engine = %q called=%v", disposition, called)
	}
	var spawn struct {
		Handle string `json:"handle"`
	}
	out, err := f.spawn.Execute(f.ctx, json.RawMessage(`{"agent_name":"drill-child","prompt":"`+shortDebugChildPrompt+`","label":"Drill","wait":30}`))
	if err != nil || json.Unmarshal([]byte(out.Content), &spawn) != nil || !strings.HasPrefix(spawn.Handle, "a") || len(spawn.Handle) != 5 {
		t.Fatalf("serve spawn receipt = %s, %v", out.Content, err)
	}
}
