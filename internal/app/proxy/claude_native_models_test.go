package proxy

import (
	"io"
	"net/http"
	"net/url"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/providers/anthropic"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestClaudeNativeModelCatalogUsesScopedTunnel(t *testing.T) {
	f := newClaudeSharedHTTPFixture(t, func(w http.ResponseWriter, r *http.Request) {
		if payload := claudeSharedOAuthRequest(t, r); payload["grant_type"] != "authorization_code" {
			t.Error("unexpected catalog OAuth exchange")
		}
		claudeSharedIssueCode(w, 3600, sharedFixtureScope)
	}, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" || r.Header.Get("Anthropic-Version") != "2023-06-01" {
			t.Errorf("unexpected upstream catalog request: %s %s", r.Method, r.URL.RequestURI())
		}
		switch r.URL.Query().Get("after_id") {
		case "":
			io.WriteString(w, `{"data":[{"id":"claude-opus-fixture"}],"has_more":true,"last_id":"claude-opus-fixture"}`)
		case "claude-opus-fixture":
			io.WriteString(w, `{"data":[{"id":"claude-mythos-fixture","capabilities":{"effort":{"supported":true,"high":{"supported":true}}}}]}`)
		default:
			t.Error("unexpected pagination cursor")
			w.WriteHeader(http.StatusBadRequest)
		}
	})
	device, _ := claudeSharedEnrolledWorkers(t, f)
	route, err := url.Parse(device.URL)
	must.NoErr(t, err)
	client, err := proxyclient.NewClaudeNativeModelClient(t.Context(), f.server.URL+route.EscapedPath(), device.Token)
	must.NoErr(t, err)
	defer client.CloseIdleConnections()
	models, err := anthropic.ListModelsWithScopedClient(t.Context(), client)
	if err != nil || len(models) != 2 || models[1].ID != "claude-mythos-fixture" || !slices.Equal(models[1].ReasoningEfforts, []string{"high"}) {
		t.Fatalf("catalog = %+v, err = %v", models, err)
	}
	for _, target := range []string{"https://other.example/v1/models", "https://" + claudeAPIHost + "/v1/messages"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, target, nil)
		must.NoErr(t, err)
		if resp, err := client.Transport.RoundTrip(req); err == nil {
			resp.Body.Close()
			t.Fatalf("scoped model client accepted %s", target)
		}
	}
	f.assertAccesses(t, sharedFixtureAccess, sharedFixtureAccess)
}
