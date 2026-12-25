package serve

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

type stubModelLister struct {
	*mockprovider.MockProvider
	models []core.ModelInfo
	calls  atomic.Int32
}

func (l *stubModelLister) ListModels(context.Context) ([]core.ModelInfo, error) {
	l.calls.Add(1)
	return l.models, nil
}

func liveCatalogTestServer(t *testing.T) *serveServer {
	t.Helper()
	clearProviderCredentialEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	s := &serveServer{
		cfgRef: &config.Config{
			DefaultProvider: "chatgpt",
			Providers: map[string]config.ProviderConfig{
				"chatgpt": {
					Model:         "gpt-6.2-sol-medium",
					AllowedModels: []string{"gpt-6-luna", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.1-terra", "gpt-6.3-astra"},
				},
				"claude-bin": {
					Model:         "sonnet",
					AllowedModels: []string{"sonnet", "fable", "haiku", "opus"},
				},
				"agy-bin": {
					Type:  config.ProviderTypeAgyBin,
					Model: "gemini-3.6-flash-high",
				},
				"gemini": {
					APIKey: "test-key",
					Model:  "gemini-4-neon",
					Models: []string{"gemini-4-neon", "gemini-3-flash-preview"},
				},
				"anthropic": {
					APIKey: "test-key",
					Model:  "claude-sonnet-4-6",
					Models: []string{"claude-opus-5-6", "claude-sonnet-4-6", "claude-haiku-4-5-20251001"},
				},
				"mistral": {
					Type:   config.ProviderTypeOpenAICompat,
					Model:  "nemochonk-ultra",
					Models: []string{"nemochonk-ultra"},
					ModelConfigs: []config.ProviderModelConfig{{
						ID: "nemochonk-ultra", Alias: "Mistral 5 Nano Ultra",
					}},
				},
			},
		},
		store: sessiontest.New(t),
	}
	s.providerCreds.Detect = func(name string) bool {
		_, ok := s.cfgRef.Providers[name]
		return ok
	}
	s.setCachedModelsForProvider("agy-bin", []core.ModelInfo{
		{ID: "gemini-4-neon", DisplayName: "Gemini Neon"},
		{ID: "gemini-4-carbon", DisplayName: "Gemini Carbon"},
		{ID: "gemini-helium", DisplayName: "Gemini Helium"},
		{ID: "gemini-pro-orchestrator-neon", DisplayName: "Orchestrator (Neon)"},
		{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5"},
		{ID: "claude-sonnet-5-5", DisplayName: "Claude Sonnet 5.5"},
	})
	return s
}

func refKeys(refs []liveModelRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = r.Provider + ":" + r.Model
	}
	return out
}

func TestLiveModelMatchesResolutionAndDisambiguation(t *testing.T) {
	s := liveCatalogTestServer(t)
	cur := liveModelRef{Provider: "chatgpt", Model: "gpt-6.2-sol", Label: "gpt-6.2-sol"}

	t.Run("unique family nickname Astra resolves exact", func(t *testing.T) {
		matches, more, exact, err := s.liveCatalog("").Matches(t.Context(), "Astra", "", cur)
		must.NoErr(t, err)
		if !exact || more || len(matches) != 1 || matches[0].Provider != "chatgpt" || matches[0].Model != "gpt-6.3-astra" {
			t.Fatalf("Astra = %+v more=%v exact=%v", matches, more, exact)
		}
	})

	t.Run("Sol is ambiguous without effort duplicate rows", func(t *testing.T) {
		matches, more, exact, err := s.liveCatalog("").Matches(t.Context(), "Sol", "", cur)
		must.NoErr(t, err)
		got := refKeys(matches)
		want := []string{"chatgpt:gpt-6.2-sol", "chatgpt:gpt-6.1-sol"}
		if exact || more || !slices.Equal(got, want) {
			t.Fatalf("Sol = %v more=%v exact=%v, want %v", got, more, exact, want)
		}
	})

	t.Run("Neon includes agy-bin and gemini and stays ambiguous", func(t *testing.T) {
		matches, _, exact, err := s.liveCatalog("").Matches(t.Context(), "Neon", "", cur)
		must.NoErr(t, err)
		got := refKeys(matches)
		if exact {
			t.Fatalf("Neon should be ambiguous, got exact %v", got)
		}
		for _, want := range []string{"agy-bin:gemini-4-neon", "agy-bin:gemini-pro-orchestrator-neon", "gemini:gemini-4-neon"} {
			if !slices.Contains(got, want) {
				t.Fatalf("Neon = %v, missing %s", got, want)
			}
		}
	})

	t.Run("Claude lists capped 5 with more across claude-bin agy-bin anthropic", func(t *testing.T) {
		matches, more, exact, err := s.liveCatalog("").Matches(t.Context(), "Claude", "", cur)
		must.NoErr(t, err)
		if exact || !more || len(matches) != 5 {
			t.Fatalf("Claude = %v more=%v exact=%v", refKeys(matches), more, exact)
		}
		providers := map[string]bool{}
		for _, m := range matches {
			providers[m.Provider] = true
		}
		if !providers["claude-bin"] || !providers["agy-bin"] || !providers["anthropic"] {
			t.Fatalf("Claude top 5 should span claude-bin, agy-bin, anthropic; got %v", refKeys(matches))
		}
	})

	t.Run("exact provider:model and unique exact model and unique label", func(t *testing.T) {
		for _, tc := range []struct {
			query string
			want  string
		}{
			{"agy-bin:gemini-4-neon", "agy-bin:gemini-4-neon"},
			{"chatgpt:gpt-6.2-sol", "chatgpt:gpt-6.2-sol"},
			{"ChatGPT Astra", "chatgpt:gpt-6.3-astra"},
			{"gpt-6.3-astra", "chatgpt:gpt-6.3-astra"},
			{"6.2 sol", "chatgpt:gpt-6.2-sol"},
			{"Helium", "agy-bin:gemini-helium"},
			{"opus", "claude-bin:opus"},
			{"Mistral 5 Nano Ultra", "mistral:nemochonk-ultra"},
		} {
			matches, _, exact, err := s.liveCatalog("").Matches(t.Context(), tc.query, "", cur)
			must.NoErr(t, err)
			if !exact || len(matches) == 0 || matches[0].Provider+":"+matches[0].Model != tc.want {
				t.Errorf("query %q = %v exact=%v, want first=%s exact=true", tc.query, refKeys(matches), exact, tc.want)
			}
		}
	})

	t.Run("fuzzy prefix numeric provider-only and multi-provider Astra never exact", func(t *testing.T) {
		for _, q := range []string{"ast", "ChatGPT ast", "gpt 6", "6.3", "claude-bin", "gemini-4-neon", "Gemini Neon"} {
			matches, _, exact, err := s.liveCatalog("").Matches(t.Context(), q, "", cur)
			must.NoErr(t, err)
			if exact || len(matches) == 0 {
				t.Errorf("query %q = %v exact=%v, want non-empty exact=false", q, refKeys(matches), exact)
			}
		}
		// Add OpenAI Astra alongside ChatGPT Astra: "Astra" must now ask.
		s.cfgRef.Providers["openai"] = config.ProviderConfig{APIKey: "test-key", Model: "gpt-6.3-astra", Models: []string{"gpt-6.3-astra"}}
		matches, _, exact, err := s.liveCatalog("").Matches(t.Context(), "Astra", "", cur)
		must.NoErr(t, err)
		got := refKeys(matches)
		if exact || len(got) != 2 || !slices.Contains(got, "chatgpt:gpt-6.3-astra") || !slices.Contains(got, "openai:gpt-6.3-astra") {
			t.Fatalf("multi-provider Astra = %v exact=%v", got, exact)
		}
	})
}

func TestLiveModelMatchesAgyLocalDiscoveryAndNoLiveFanout(t *testing.T) {
	s := liveCatalogTestServer(t)
	s.cleanModelProviders() // cold cache for all providers

	agyLister := &stubModelLister{
		MockProvider: mockprovider.NewMockProvider("agy-bin"),
		models: []core.ModelInfo{
			{ID: "gemini-4-neon", DisplayName: "Gemini Neon"},
			{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5"},
		},
	}
	anthropicLister := &stubModelLister{
		MockProvider: mockprovider.NewMockProvider("anthropic"),
		models:       []core.ModelInfo{{ID: "should-not-be-fetched"}},
	}
	s.modelsProviders = map[string]core.Provider{
		"agy-bin":   agyLister,
		"anthropic": anthropicLister,
	}

	cur := liveModelRef{Provider: "chatgpt", Model: "gpt-6.2-sol", Label: "gpt-6.2-sol"}
	matches, _, exact, err := s.liveCatalog("").Matches(t.Context(), "Neon", "", cur)
	must.NoErr(t, err)
	if exact {
		t.Fatalf("Neon should be ambiguous across agy-bin and gemini, got %v", refKeys(matches))
	}
	if !slices.Contains(refKeys(matches), "agy-bin:gemini-4-neon") {
		t.Fatalf("cold agy-bin missing from Neon matches: %v", refKeys(matches))
	}
	if agyLister.calls.Load() != 1 {
		t.Fatalf("agy-bin local discovery calls = %d, want 1", agyLister.calls.Load())
	}
	if anthropicLister.calls.Load() != 0 {
		t.Fatalf("non-agy provider ListModels called %d times, want 0 (no live fanout)", anthropicLister.calls.Load())
	}
	// Second lookup must reuse cached rows without re-running agy discovery.
	_, _, _, err = s.liveCatalog("").Matches(t.Context(), "Neon", "", cur)
	must.NoErr(t, err)
	if agyLister.calls.Load() != 1 {
		t.Fatalf("cached agy-bin re-triggered discovery: calls=%d", agyLister.calls.Load())
	}
}

func TestLiveModelMatchesLargeCatalogPrioritizationAndPolicy(t *testing.T) {
	clearProviderCredentialEnv(t)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	store := sessiontest.New(t)

	var alphaModels, betaModels []string
	for i := 1; i <= 1000; i++ {
		alphaModels = append(alphaModels, fmt.Sprintf("alpha-%02d", i))
		betaModels = append(betaModels, fmt.Sprintf("beta-%02d", i))
	}
	s := &serveServer{
		cfgRef: &config.Config{
			DefaultProvider: "beta",
			Providers: map[string]config.ProviderConfig{
				"alpha": {Type: config.ProviderTypeOpenAICompat, Model: "alpha-01", Models: alphaModels},
				"beta":  {Type: config.ProviderTypeOpenAICompat, Model: "beta-01", Models: betaModels},
			},
		},
		store: store,
	}
	s.providerCreds.Detect = func(name string) bool { return name == "alpha" || name == "beta" }

	// Recent model on current provider rises to #1.
	config.RecordModelUseAsync("alpha:alpha-12")
	config.FlushModelHistoryAsync()
	cur := liveModelRef{Provider: "alpha", Model: "alpha-01", Label: "alpha-01"}
	matches, more, exact, err := s.liveCatalog("").Matches(t.Context(), "", "", cur)
	must.NoErr(t, err)
	if exact || !more || len(matches) != 5 {
		t.Fatalf("large browse = %v more=%v exact=%v", refKeys(matches), more, exact)
	}
	if matches[0].Provider != "alpha" || matches[0].Model != "alpha-12" {
		t.Fatalf("recent current-provider model should rank first, got %v", refKeys(matches))
	}
	if matches[1].Provider != "alpha" || matches[1].Model != "alpha-01" {
		t.Fatalf("default current-provider model should follow recent, got %v", refKeys(matches))
	}

	// Provider filter scopes browse cleanly.
	betaOnly, more, exact, err := s.liveCatalog("").Matches(t.Context(), "", "beta", cur)
	must.NoErr(t, err)
	if exact || !more || len(betaOnly) != 5 || !strings.HasPrefix(betaOnly[0].Model, "beta-") {
		t.Fatalf("provider filter beta = %v more=%v exact=%v", refKeys(betaOnly), more, exact)
	}

	// Session model policy restricts eligible results and blocks disallowed exact targets.
	must.NoErr(t, store.Create(t.Context(), &session.Session{
		ID:          "restricted",
		Provider:    "alpha",
		ProviderKey: "alpha",
		Model:       "alpha-01",
		Mode:        session.ModeChat,
		Origin:      session.OriginWeb,
		ModelPolicy: modelpolicy.Policy{}.With("locked", []string{"alpha:alpha-03", "beta:beta-02"}),
	}))
	restricted, more, exact, err := s.liveCatalog("restricted").Matches(t.Context(), "", "", cur)
	must.NoErr(t, err)
	got := refKeys(restricted)
	want := []string{"alpha:alpha-03", "beta:beta-02"}
	if exact || more || !slices.Equal(got, want) {
		t.Fatalf("restricted = %v more=%v exact=%v, want %v", got, more, exact, want)
	}
	blocked, _, exact, err := s.liveCatalog("restricted").Matches(t.Context(), "alpha:alpha-01", "", cur)
	must.NoErr(t, err)
	if exact || len(blocked) != 0 {
		t.Fatalf("blocked model leaked: %v exact=%v", refKeys(blocked), exact)
	}

	// Canceled context fails closed.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, _, err := s.liveCatalog("restricted").Matches(canceledCtx, "", "", cur); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v, want context.Canceled", err)
	}
}

func TestLiveModelExplicitColdProvider(t *testing.T) {
	s := liveCatalogTestServer(t)
	s.cfgRef.Providers["local"] = config.ProviderConfig{Type: config.ProviderTypeOpenAICompat, Model: "local-default"}
	lister := &stubModelLister{MockProvider: mockprovider.NewMockProvider("local"), models: []core.ModelInfo{{ID: "fresh-model"}}}
	s.modelsProviders = map[string]core.Provider{"local": lister}
	got, _, exact, err := s.liveCatalog("").Matches(t.Context(), "local:fresh-model", "", liveModelRef{})
	if err != nil || !exact || len(got) != 1 || got[0].Model != "fresh-model" || lister.calls.Load() != 1 {
		t.Fatalf("cold provider = %v exact=%t calls=%d err=%v", got, exact, lister.calls.Load(), err)
	}
}
