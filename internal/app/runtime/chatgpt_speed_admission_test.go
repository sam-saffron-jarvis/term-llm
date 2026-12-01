package runtime

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestChatGPTSpeedSuffixAdmission(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	type wireRequest struct {
		Model     string `json:"model"`
		Tier      string `json:"service_tier"`
		Reasoning struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	wire := make(chan wireRequest, 5)
	var discoveries atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sol/models":
			discoveries.Add(1)
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.2-sol","supported_reasoning_levels":["low","high"],"service_tiers":[{"id":"priority"},{"id":"ultrafast"}]},{"slug":"gpt-6.2-sol-high-ultrafast"},{"slug":"disallowed","additional_speed_tiers":["ultrafast"]}]}`)
		case "/fast-only/models":
			fmt.Fprint(w, `{"models":[{"slug":"gpt-6.2-sol","supported_reasoning_levels":["low"],"additional_speed_tiers":["fast"]}]}`)
		case "/sol/responses":
			var got wireRequest
			if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
				t.Errorf("decode Responses request: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			wire <- got
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"usage\":{\"input_tokens\":1,\"output_tokens\":1}}}\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	if err := proxyclient.Register([]proxyclient.Binding{
		{Root: srv.URL + "/sol", Kind: "chatgpt", Token: "test-scoped-proxy-token"},
		{Root: srv.URL + "/fast-only", Kind: "chatgpt", Token: "test-scoped-proxy-token"},
	}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, route, model, tier, effort, overrideEffort string
		allowed                                          string
		deny                                             bool
	}{
		{name: "cold ultrafast", route: "/sol", model: "gpt-6.2-sol-low-ultrafast", tier: "ultrafast", effort: "low"},
		{name: "fast", route: "/sol", model: "gpt-6.2-sol-fast", tier: "priority"},
		{name: "effort pin admits speed", route: "/sol", model: "gpt-6.2-sol-low-fast", tier: "priority", effort: "low", allowed: "gpt-6.2-sol-low"},
		{name: "request effort override", route: "/sol", model: "gpt-6.2-sol-low-fast", tier: "priority", effort: "high", overrideEffort: "high"},
		{name: "another effort denied", route: "/sol", model: "gpt-6.2-sol-high-fast", allowed: "gpt-6.2-sol-low", deny: true},
		{name: "literal model denied", route: "/sol", model: "gpt-6.2-sol-high-ultrafast", deny: true},
		{name: "unsupported effort denied", route: "/sol", model: "gpt-6.2-sol-max-ultrafast", deny: true},
		{name: "unlisted base denied", route: "/sol", model: "disallowed-ultrafast", deny: true},
		{name: "other route cannot borrow ultrafast", route: "/fast-only", model: "gpt-6.2-sol-low-ultrafast", deny: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowed := tc.allowed
			if allowed == "" {
				allowed = "gpt-6.2-sol"
			}
			root := srv.URL + tc.route
			cfg := &config.Config{DefaultProvider: "chatgpt", Providers: map[string]config.ProviderConfig{
				"chatgpt": {Type: config.ProviderTypeChatGPT, Model: "gpt-6.2-sol", BaseURL: root, ProxyBinding: root, AllowedModels: []string{allowed}},
			}}
			in := ModelSelectionInput{
				ProviderFlag: "chatgpt:" + tc.model,
			}
			selected, _, err := SelectRunModel(t.Context(), cfg, in)
			if tc.deny {
				if err == nil || !strings.Contains(err.Error(), "providers.chatgpt.allowed_models") {
					t.Fatalf("expected provider allowlist denial, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p, err := llm.NewProviderByNameNoRetry(cfg, selected.Provider, selected.Model)
			if err != nil {
				t.Fatal(err)
			}
			stream, err := p.Stream(t.Context(), core.Request{ReasoningEffort: tc.overrideEffort, Messages: []core.Message{core.UserText("test")}})
			if err != nil {
				t.Fatal(err)
			}
			defer stream.Close()
			for {
				if _, err := stream.Recv(); err == io.EOF {
					break
				} else if err != nil {
					t.Fatal(err)
				}
			}
			select {
			case got := <-wire:
				if got.Model != "gpt-6.2-sol" || got.Tier != tc.tier || got.Reasoning.Effort != tc.effort {
					t.Fatalf("wire model/effort/tier = %q/%q/%q; want gpt-6.2-sol/%s/%s", got.Model, got.Reasoning.Effort, got.Tier, tc.effort, tc.tier)
				}
			default:
				t.Fatal("no inference request reached the fixture")
			}
		})
	}
	if got := discoveries.Load(); got != 1 {
		t.Fatalf("sol proxy catalog fetched %d times, want once", got)
	}
}
