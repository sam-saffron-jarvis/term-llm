package serve

import (
	"context"
	"github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"testing"
)

// serveServer values built without an owner (tests, legacy paths) must still
// shut down cleanly.
func TestAgentHostOwnerNilShutdown(t *testing.T) {
	var owner *runtime.AgentHostOwner
	must.NoErr(t, owner.Shutdown(context.Background()), "nil owner Shutdown()")
	s := &serveServer{}
	must.NoErr(t, s.agentOwner.Shutdown(context.Background()), "ownerless server Shutdown()")
}
