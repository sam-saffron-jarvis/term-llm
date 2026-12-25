package responsesproviders

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatGPTProxyCatalogSharedAcrossProvidersAndScopedToRoute(t *testing.T) {
	if !runProxyCatalogTestInChild(t) {
		return
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	const origin = "https://chatgpt-catalog-cache.example.test"
	const first = origin + "/first"
	const second = origin + "/second"
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{
		{Root: first, Kind: "chatgpt", Token: "test-scoped-proxy-token"},
		{Root: second, Kind: "chatgpt", Token: "test-scoped-proxy-token"},
	}))
	calls := map[string]int{}
	origClient := chatGPTHTTPClient
	t.Cleanup(func() { chatGPTHTTPClient = origClient })
	chatGPTHTTPClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		root := strings.TrimSuffix(req.URL.Path, "/models")
		calls[root]++
		model := fmt.Sprintf("%s-%d", strings.TrimPrefix(root, "/"), calls[root])
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"models":[{"slug":%q,"supported_reasoning_levels":["low"]}]}`, model)))}, nil
	})}
	provider := func(root string) *ChatGPTProvider {
		t.Helper()
		creds, err := credentials.GetChatGPTCredentialsForEndpoint(root)
		if err != nil || !creds.Delegated() {
			t.Fatalf("expected delegated credentials, got %v", err)
		}
		return NewChatGPTProviderWithCredsAndOptions(creds, "", ChatGPTProviderOptions{BaseURL: root})
	}
	ctx := context.Background()
	for _, root := range []string{first, second} {
		scope, err := provider(root).delegatedCatalogScope()
		must.NoErr(t, err)
		key := scope.id
		t.Cleanup(func() {
			proxyChatGPTCatalogs.Lock()
			delete(proxyChatGPTCatalogs.entries, key)
			proxyChatGPTCatalogs.Unlock()
		})
	}
	assertCatalog := func(root, want string) []ModelInfo {
		t.Helper()
		models, err := provider(root).ListModelsForProvider(ctx, "chatgpt")
		if err != nil || len(models) != 1 || models[0].ID != want {
			t.Fatalf("got %v, %v; want %s", models, err, want)
		}
		return models
	}

	models := assertCatalog(first, "first-1")
	models[0].ReasoningEfforts[0] = "modified"
	if got := assertCatalog(first, "first-1")[0].ReasoningEfforts[0]; got != "low" {
		t.Fatalf("a caller mutated cached metadata: %s", got)
	}
	assertCatalog(second, "second-1")
	scope, err := provider(first).delegatedCatalogScope()
	must.NoErr(t, err)
	delegatedPath, err := scope.path()
	must.NoErr(t, err)
	must.NoErr(t, os.Remove(delegatedPath))
	assertCatalog(first, "first-1") // Warm discovery does not need the disk file.
	if calls["/first"] != 1 || calls["/second"] != 1 {
		t.Fatalf("expected one catalog request per route: %v", calls)
	}
	refreshed, err := provider(first).RefreshModelsForProvider(ctx, "chatgpt")
	if err != nil || len(refreshed) != 1 || refreshed[0].ID != "first-2" {
		t.Fatalf("forced refresh did not bypass cache: %v, %v", refreshed, err)
	}
	assertCatalog(first, "first-2")

	key := scope.id
	forgetChatGPTProxyCatalog(scope)
	assertCatalog(first, "first-2") // Disk hit after dropping the in-process entry.
	if calls["/first"] != 2 {
		t.Fatalf("disk hit unexpectedly fetched the catalog: %v", calls)
	}
	proxyChatGPTCatalogs.Lock()
	entry := proxyChatGPTCatalogs.entries[key]
	entry.FetchedAt = time.Now().Add(-chatGPTModelsCacheTTL - time.Second)
	proxyChatGPTCatalogs.entries[key] = entry
	proxyChatGPTCatalogs.Unlock()
	must.NoErr(t, scope.save(entry))
	assertCatalog(first, "first-3")
	path, err := chatGPTModelCachePath(chatGPTModelsCacheFile)
	must.NoErr(t, err)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("delegated facts must not populate the direct account's disk cache: %v", err)
	}
}

func TestChatGPTProxyStreamResolvesEffortFromRouteCatalog(t *testing.T) {
	if !runProxyCatalogTestInChild(t) {
		return
	}
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	must.NoErr(t, saveChatGPTModelsCache(chatGPTModelsCache{
		ClientVersion: chatGPTModelsClientVersion, FetchedAt: time.Now(),
		Models: []ModelInfo{{ID: "gpt-6.2-sol", ServiceTiers: []ModelServiceTier{{ID: "priority"}}, ReasoningEfforts: []string{"high"}}},
	}))
	type wireRequest struct {
		Model     string `json:"model"`
		Tier      string `json:"service_tier"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	requests := make(chan wireRequest, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/variants/models":
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.2-sol","context_window":12345,"supported_reasoning_levels":["low","medium","high"],"service_tiers":[{"id":"priority"},{"id":"ultrafast"}]},{"slug":"fast-only","additional_speed_tiers":["fast"]},{"slug":"legacy","additional_speed_tiers":["ultrafast"]},{"slug":"gpt-6.2-sol-low-ultrafast"}]}`)
		case "/literal/models":
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.2-sol","supported_reasoning_levels":["medium"]},{"slug":"gpt-6.2-sol-medium"},{"slug":"gpt-6.2-sol-high-fast"}]}`)
		case "/variants/responses", "/literal/responses":
			var got wireRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode Responses request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			requests <- got
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1,\"total_tokens\":2}}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	must.NoErr(t, proxyclient.Register([]proxyclient.Binding{
		{Root: srv.URL + "/variants", Kind: "chatgpt", Token: "test-scoped-proxy-token"},
		{Root: srv.URL + "/literal", Kind: "chatgpt", Token: "test-scoped-proxy-token"},
	}))

	for _, tc := range []struct {
		name, route, configured, override, explicitEffort, wantModel, wantEffort, wantTier string
		explicitTier                                                                       bool
		defaultTier                                                                        string
	}{
		{name: "cold configured default", route: "variants", configured: "gpt-6.2-sol-medium", wantModel: "gpt-6.2-sol", wantEffort: "medium"},
		{name: "request suffix", route: "variants", configured: "gpt-6.2-sol-medium", override: "gpt-6.2-sol-high", wantModel: "gpt-6.2-sol", wantEffort: "high"},
		{name: "explicit effort", route: "variants", configured: "gpt-6.2-sol-medium", override: "gpt-6.2-sol-high", explicitEffort: "low", wantModel: "gpt-6.2-sol", wantEffort: "low"},
		{name: "suffix-free override inherits default", route: "variants", configured: "gpt-6.2-sol-medium", override: "gpt-6.2-sol", wantModel: "gpt-6.2-sol", wantEffort: "medium"},
		{name: "unsupported suffix stays literal", route: "variants", configured: "gpt-6.2-sol-max", wantModel: "gpt-6.2-sol-max"},
		{name: "plain fast default", route: "variants", configured: "gpt-6.2-sol-fast", wantModel: "gpt-6.2-sol", wantTier: "priority"},
		{name: "effort fast default", route: "variants", configured: "gpt-6.2-sol-high-fast", wantModel: "gpt-6.2-sol", wantEffort: "high", wantTier: "priority"},
		{name: "effort fast override", route: "variants", configured: "gpt-6.2-sol", override: "gpt-6.2-sol-high-fast", wantModel: "gpt-6.2-sol", wantEffort: "high", wantTier: "priority"},
		{name: "effort ultrafast override", route: "variants", configured: "gpt-6.2-sol", override: "gpt-6.2-sol-high-ultrafast", wantModel: "gpt-6.2-sol", wantEffort: "high", wantTier: "ultrafast"},
		{name: "unadvertised ultrafast stays literal on another route", route: "literal", configured: "gpt-6.2-sol-ultrafast", wantModel: "gpt-6.2-sol-ultrafast"},
		{name: "advertised exact ultrafast ID stays literal", route: "variants", configured: "gpt-6.2-sol-low-ultrafast", wantModel: "gpt-6.2-sol-low-ultrafast"},
		{name: "legacy advertised ultrafast", route: "variants", configured: "legacy-ultrafast", wantModel: "legacy", wantTier: ServiceTierUltrafast},
		{name: "ultrafast config falls back to fast", route: "variants", configured: "fast-only", defaultTier: "ULTRAFAST", wantModel: "fast-only", wantTier: ServiceTierFast},
		{name: "ultrafast config falls back to standard", route: "literal", configured: "gpt-6.2-sol", defaultTier: ServiceTierUltrafast, wantModel: "gpt-6.2-sol"},
		{name: "explicit standard clears ultrafast", route: "variants", configured: "gpt-6.2-sol-high-ultrafast", explicitTier: true, wantModel: "gpt-6.2-sol", wantEffort: "high"},
		{name: "explicit tier clears fast", route: "variants", configured: "gpt-6.2-sol-high-fast", explicitTier: true, wantModel: "gpt-6.2-sol", wantEffort: "high"},
		{name: "unsupported effort fast stays literal", route: "variants", configured: "gpt-6.2-sol-max-fast", wantModel: "gpt-6.2-sol-max-fast"},
		{name: "unadvertised fast stays literal on another route", route: "literal", configured: "gpt-6.2-sol-fast", wantModel: "gpt-6.2-sol-fast"},
		{name: "exact fast ID on another route", route: "literal", configured: "gpt-6.2-sol-high-fast", wantModel: "gpt-6.2-sol-high-fast"},
		{name: "exact ID on another route", route: "literal", configured: "gpt-6.2-sol-medium", wantModel: "gpt-6.2-sol-medium"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := srv.URL + "/" + tc.route
			p, err := NewChatGPTProviderWithOptions(tc.configured, ChatGPTProviderOptions{BaseURL: root, ServiceTier: tc.defaultTier})
			must.NoErr(t, err)
			stream, err := p.Stream(context.Background(), Request{
				Model: tc.override, ReasoningEffort: tc.explicitEffort, ServiceTierSet: tc.explicitTier, Messages: []Message{UserText("hello")},
			})
			must.NoErr(t, err)
			defer stream.Close()
			drainStreamToDone(t, stream)
			var selected core.ModelSelection
			observeCtx := core.WithModelSelectionObserver(t.Context(), "", func(_ context.Context, selection core.ModelSelection) { selected = selection })
			core.ObserveStreamModelSelection(observeCtx, "", stream)
			if want := (core.ModelSelection{Model: tc.wantModel, Effort: tc.wantEffort, ServiceTier: tc.wantTier}); selected != want {
				t.Fatalf("reported selection = %+v, want %+v", selected, want)
			}
			if tc.wantModel == "gpt-6.2-sol" && tc.wantTier == ServiceTierFast {
				if limit, err := p.effectiveInputLimit(context.Background(), chooseModel(tc.override, tc.configured)); err != nil || limit != 12345 {
					t.Fatalf("context limit = %d, %v; want 12345", limit, err)
				}
			}
			got := <-requests
			if got.Model != tc.wantModel || got.Reasoning.Effort != tc.wantEffort || got.Tier != tc.wantTier {
				t.Fatalf("wire model/effort/tier = %q/%q/%q, want %q/%q/%q", got.Model, got.Reasoning.Effort, got.Tier, tc.wantModel, tc.wantEffort, tc.wantTier)
			}
		})
	}
}
