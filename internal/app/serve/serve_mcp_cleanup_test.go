package serve

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMCPCleanupUsesServerOriginNotNamePrefix(t *testing.T) {
	rt := &serveRuntime{engine: engine.NewEngine(mockprovider.NewMockProvider("cleanup"), nil)}
	for _, name := range []string{"docs.test__local", "docs_test__local"} {
		must.NoErr(t, rt.engine.RegisterTool(serveMCPFakeTool{name: name}))
	}
	remote := mcp.NewCatalogMCPTool(nil, mcp.CatalogTool{Server: "docs.test", OriginalName: "action", Name: "docs_test__action"})
	must.NoErr(t, rt.engine.RegisterTool(remote))
	rt.unregisterMCPServerToolsLocked("docs.test")
	if _, ok := rt.engine.Tools().Get("docs_test__action"); ok {
		t.Fatal("sanitized remote tool survived server cleanup")
	}
	for _, name := range []string{"docs.test__local", "docs_test__local"} {
		if _, ok := rt.engine.Tools().Get(name); !ok {
			t.Fatalf("server cleanup deleted unrelated local tool %q", name)
		}
	}
}
