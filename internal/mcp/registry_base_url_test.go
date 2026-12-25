package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRegistryConfiguredRoot(t *testing.T) {
	called := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.Path != "/proxy/nested/v0/servers" || r.URL.Query().Get("search") != "x &?#" {
			t.Errorf("URL=%s", r.URL)
		}
		fmt.Fprint(w, `{"servers":[],"metadata":{}}`)
	}))
	defer server.Close()
	t.Setenv("MCP_REGISTRY_BASE_URL", server.URL+"/proxy/nested/")
	must.NoErr(t, must.ErrOf(NewRegistryClient().Search(context.Background(), SearchOptions{Query: "x &?#"})))
	if !called {
		t.Fatal("missing request")
	}
}
