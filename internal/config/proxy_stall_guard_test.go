package config

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"gopkg.in/yaml.v3"
)

func boolPtr(v bool) *bool          { return &v }
func intPtr(v int) *int             { return &v }
func float64Ptr(v float64) *float64 { return &v }

func loadProxyStallGuardConfig(t *testing.T, catalog *proxyDiscoveryCatalog, proxyExtra, local string) *Config {
	t.Helper()
	stubProxyDiscovery(t, func(_, _ string) (*proxyDiscoveryCatalog, error) {
		return catalog, nil
	})
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeTestConfig(t, home, "proxy:\n  url: https://proxy-stall.example.test\n  token: proxy-stall-guard-token-0123456789\n"+proxyExtra+local)
	cfg, err := LoadWithoutCredentials()
	must.NoErr(t, err, "LoadWithoutCredentials")
	return cfg
}

func TestProxyStallGuardWithMixedRouteAndAdvertisedType(t *testing.T) {
	const name = "cdck-frontier"
	for _, tc := range []struct {
		name, local                string
		remote, enabled, fromProxy bool
	}{
		{"discovery only", "", true, true, true},
		{"empty local block", "{}", true, true, true},
		{"local opt-in without remote policy", "{stall_guard: {enabled: true}}", false, true, false},
		{"local opt-out", "{stall_guard: {enabled: false}}", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inference := familyProvider(name, "inference", familyRoute(name, "openai-compatible", "/cdck-frontier/"))
			inference.Config = &proxyprofile.ClientProviderConfig{Type: ProviderTypeVLLM, Model: "CDCK/MoM"}
			if tc.remote {
				inference.Config.StallGuard = &proxyprofile.ClientStallGuard{Enabled: boolPtr(true)}
			}
			classifier := familyProvider("cdck_d3", "classification", familyRoute("cdck_d3", "typesafe", "/cdck_d3/"))
			payload := proxyDiscoveryPayload{Providers: []proxyDiscoveredProvider{inference, classifier}}
			local := "stall_guard:\n  provider: cdck_d3\n"
			if tc.local != "" {
				local += "providers:\n  cdck-frontier: " + tc.local + "\n"
			}
			cfg, root := loadFamilyProxy(t, payload, "  providers: [cdck-frontier, cdck_d3]\n", local)
			pc := cfg.Providers[name]
			if pc.Type != ProviderTypeOpenAICompat || pc.BaseURL != root+"/cdck-frontier" || pc.Model != "CDCK/MoM" {
				t.Fatalf("unexpected inference binding: type=%s url=%s model=%s", pc.Type, pc.BaseURL, pc.Model)
			}
			policy := StallGuardForProviderModelWithBase(cfg, name, pc.Model, "")
			if policy.Enabled != tc.enabled || policy.FromProxy != tc.fromProxy || cfg.StallGuardEnabled() != tc.enabled {
				t.Fatalf("unexpected guard policy: %+v", policy)
			}
			if !cfg.StallGuardClassifierAllowedForProxy() {
				t.Fatal("explicit named classifier was not available")
			}
			provider, err := cfg.Classify.ResolveProvider(cfg.StallGuard.Provider)
			must.NoErr(t, err)
			if endpoint, _, managed, err := provider.ProxyConnection(); err != nil || !managed || endpoint != root+"/cdck_d3" {
				t.Fatalf("unexpected classifier binding: endpoint=%s managed=%t err=%v", endpoint, managed, err)
			}
		})
	}
}

func TestProxyRouteRejectsExplicitLocalTypeMatchingDiscoveryHint(t *testing.T) {
	inference := familyProvider("cdck-frontier", "inference", familyRoute("cdck-frontier", "openai-compatible", "/cdck-frontier/"))
	inference.Config = &proxyprofile.ClientProviderConfig{Type: ProviderTypeVLLM}
	stubProxyDiscovery(t, func(_, _ string) (*proxyDiscoveryCatalog, error) {
		return &proxyDiscoveryCatalog{Providers: map[string]proxyDiscoveredProvider{inference.ID: inference}}, nil
	})
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	writeTestConfig(t, home, `proxy:
  url: https://proxy.example.test
  token: test-only-scoped-token
providers:
  cdck-frontier:
    type: vllm
`)
	if _, err := LoadWithoutCredentials(); err == nil || !strings.Contains(err.Error(), "conflicts with proxy route profile openai-compatible") {
		t.Fatalf("expected an explicit route type conflict, got %v", err)
	}
}

func TestStallGuardBoundsMatchProxyProfile(t *testing.T) {
	if proxyprofile.MaxStallGuardNudges != MaxStallGuardNudges {
		t.Fatalf("proxyprofile.MaxStallGuardNudges = %d, want %d", proxyprofile.MaxStallGuardNudges, MaxStallGuardNudges)
	}
	if proxyprofile.MinStallGuardNudges != 1 {
		t.Fatalf("proxyprofile.MinStallGuardNudges = %d, want 1", proxyprofile.MinStallGuardNudges)
	}
	if proxyprofile.MinStallGuardThreshold != 0 || proxyprofile.MaxStallGuardThreshold != 1 {
		t.Fatalf("proxyprofile threshold range = [%v, %v], want [0, 1]", proxyprofile.MinStallGuardThreshold, proxyprofile.MaxStallGuardThreshold)
	}
}

func TestProxyDiscoverySendsStallGuardCapability(t *testing.T) {
	resetProxyDiscoveryCache()
	t.Cleanup(resetProxyDiscoveryCache)

	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_proxy/client/v2/providers" {
			http.NotFound(w, r)
			return
		}
		gotHeader = r.Header.Get(proxyprofile.ClassificationDiscoveryHeader)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"revision": 1, "providers": []any{}})
	}))
	defer srv.Close()

	must.NoErr(t, must.ErrOf(discoverProxyProviders(srv.URL, "capability-check-token-0123456789")), "discoverProxyProviders")
	var tokens []string
	for _, tok := range strings.Split(gotHeader, ",") {
		tokens = append(tokens, strings.TrimSpace(tok))
	}
	found := false
	for _, tok := range tokens {
		if tok == proxyprofile.StallGuardDiscoveryCapability {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("%s = %q; missing %q", proxyprofile.ClassificationDiscoveryHeader, gotHeader, proxyprofile.StallGuardDiscoveryCapability)
	}
}

func TestProxyStallGuardResolutionOrderPerField(t *testing.T) {
	// Exercise each resolution step (5 -> 4 -> 3 -> 2 -> 1) independently for
	// enabled, shadow, threshold, max_nudges, and FromProxy attribution.
	catalog := &proxyDiscoveryCatalog{
		Providers: map[string]proxyDiscoveredProvider{
			"p4": {
				ID:     "p4",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "p4", LocalPrefix: "/p4/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type:  ProviderTypeVLLM,
					Model: "base-model",
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled:   boolPtr(true),
						Shadow:    boolPtr(true),
						Threshold: float64Ptr(0.4),
						MaxNudges: intPtr(2),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID: "m3",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Shadow:    boolPtr(false),
								Threshold: float64Ptr(0.3),
								MaxNudges: intPtr(3),
							},
						},
						{
							ID: "m3-off",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled: boolPtr(false),
							},
						},
						{
							ID: "m3-partial",
							StallGuard: &proxyprofile.ClientStallGuard{
								Threshold: float64Ptr(0.35),
							},
						},
					},
				},
			},
			"p2": {
				ID:     "p2",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "p2", LocalPrefix: "/p2/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled:   boolPtr(true),
						Shadow:    boolPtr(false),
						Threshold: float64Ptr(0.4),
						MaxNudges: intPtr(2),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID: "m-local",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Shadow:    boolPtr(false),
								Threshold: float64Ptr(0.3),
								MaxNudges: intPtr(2),
							},
						},
					},
				},
			},
			"p2-shadow": {
				ID:     "p2-shadow",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "p2-shadow", LocalPrefix: "/p2s/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled: boolPtr(true),
						Shadow:  boolPtr(false),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID: "active-remote",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled: boolPtr(true),
								Shadow:  boolPtr(false),
							},
						},
					},
				},
			},
			"p-partial": {
				ID:     "p-partial",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "p-partial", LocalPrefix: "/pp/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled: boolPtr(true),
					},
				},
			},
		},
	}

	local := `
stall_guard:
  shadow: true
  threshold: 0.55
  max_nudges: 3
providers:
  p2:
    stall_guard:
      enabled: true
      shadow: true
      threshold: 0.25
      max_nudges: 1
    models:
      - id: m-local
        stall_guard:
          threshold: 0.15
          max_nudges: 3
          shadow: false
      - id: m-local-off
        stall_guard:
          enabled: false
  p2-shadow:
    stall_guard:
      shadow: true
  p-partial:
    stall_guard:
      threshold: 0.65
`

	cfg := loadProxyStallGuardConfig(t, catalog, "", local)
	if !cfg.StallGuardEnabled() {
		t.Fatal("StallGuardEnabled() = false, want true")
	}

	// Discovered policy must NOT be copied into exported local StallGuard fields
	// or ModelConfigs[].StallGuard.
	p4 := cfg.Providers["p4"]
	if p4.StallGuard == nil || p4.StallGuard.Enabled != nil || p4.StallGuard.Shadow != nil || p4.StallGuard.Threshold != nil || p4.StallGuard.MaxNudges != nil {
		t.Fatalf("discovered policy leaked into exported provider StallGuard fields: %+v", p4.StallGuard)
	}
	for _, mc := range p4.ModelConfigs {
		if mc.StallGuard != nil {
			t.Fatalf("discovered model StallGuard leaked into ModelConfigs: %+v", mc)
		}
	}
	// Entries with only id + stall_guard stay in Models without inventing empty ModelConfigs.
	if len(p4.Models) != 3 || len(p4.ModelConfigs) != 0 {
		t.Fatalf("p4 Models=%v ModelConfigs=%+v; want 3 Models and 0 ModelConfigs", p4.Models, p4.ModelConfigs)
	}

	cases := []struct {
		name     string
		provider string
		model    string
		want     StallGuardPolicy
	}{
		{
			name:     "step 5 shared defaults for unconfigured provider",
			provider: "unknown",
			model:    "any",
			want:     StallGuardPolicy{Enabled: false, Shadow: true, Threshold: 0.55, MaxNudges: 3, FromProxy: false},
		},
		{
			name:     "step 4 discovered provider for unlisted model",
			provider: "p4",
			model:    "unlisted",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.4, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "step 4 discovered provider when model empty uses default model",
			provider: "p4",
			model:    "",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.4, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "step 3 discovered model overrides all fields from step 4",
			provider: "p4",
			model:    "m3",
			want:     StallGuardPolicy{Enabled: true, Shadow: false, Threshold: 0.3, MaxNudges: 3, FromProxy: true},
		},
		{
			name:     "step 3 discovered model opt-out clears FromProxy",
			provider: "p4",
			model:    "m3-off",
			want:     StallGuardPolicy{Enabled: false, Shadow: true, Threshold: 0.4, MaxNudges: 2, FromProxy: false},
		},
		{
			name:     "step 3 partial discovered model inherits step 4 enabled and FromProxy",
			provider: "p4",
			model:    "m3-partial",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.35, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "step 2 local provider overrides discovered provider and clears FromProxy",
			provider: "p2",
			model:    "unlisted",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.25, MaxNudges: 1, FromProxy: false},
		},
		{
			name:     "step 1 local model overrides step 2 and discovered model",
			provider: "p2",
			model:    "m-local",
			want:     StallGuardPolicy{Enabled: true, Shadow: false, Threshold: 0.15, MaxNudges: 3, FromProxy: false},
		},
		{
			name:     "step 1 local model opt-out wins over local and discovered enablement",
			provider: "p2",
			model:    "m-local-off",
			want:     StallGuardPolicy{Enabled: false, Shadow: true, Threshold: 0.25, MaxNudges: 1, FromProxy: false},
		},
		{
			name:     "local provider shadow:true cannot be switched to active by discovered model",
			provider: "p2-shadow",
			model:    "active-remote",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.55, MaxNudges: 3, FromProxy: true},
		},
		{
			name:     "local provider threshold keeps FromProxy when enabled came from proxy",
			provider: "p-partial",
			model:    "any",
			want:     StallGuardPolicy{Enabled: true, Shadow: true, Threshold: 0.65, MaxNudges: 3, FromProxy: true},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StallGuardForProviderModelWithBase(cfg, tc.provider, tc.model, "")
			if got != tc.want {
				t.Fatalf("StallGuardForProviderModelWithBase(%q, %q) = %+v, want %+v", tc.provider, tc.model, got, tc.want)
			}
		})
	}
}

func TestProxyStallGuardHardLocalOptOut(t *testing.T) {
	catalog := &proxyDiscoveryCatalog{
		Providers: map[string]proxyDiscoveredProvider{
			"optout-only": {
				ID:     "optout-only",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "optout-only", LocalPrefix: "/oo/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled:   boolPtr(true),
						Shadow:    boolPtr(true),
						Threshold: float64Ptr(0.8),
						MaxNudges: intPtr(3),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID: "remote-on",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Shadow:    boolPtr(false),
								Threshold: float64Ptr(0.9),
								MaxNudges: intPtr(2),
							},
						},
					},
				},
			},
		},
	}

	// Hard local opt-out alone: StallGuardEnabled must be false and every
	// discovered provider + model stall_guard field must be discarded.
	cfg := loadProxyStallGuardConfig(t, catalog, "", `
providers:
  optout-only:
    stall_guard:
      enabled: false
`)
	if cfg.StallGuardEnabled() {
		t.Fatal("StallGuardEnabled() = true despite hard local opt-out")
	}
	for _, model := range []string{"remote-on", "unlisted"} {
		got := StallGuardForProviderModelWithBase(cfg, "optout-only", model, "")
		want := StallGuardPolicy{Enabled: false, Shadow: false, Threshold: DefaultStallGuardThreshold, MaxNudges: DefaultStallGuardMaxNudges, FromProxy: false}
		if got != want {
			t.Fatalf("model %q = %+v, want %+v (discovered fields leaked past hard opt-out)", model, got, want)
		}
	}

	// Hard local opt-out with an explicit local model opt-in: local model still
	// works and inherits only local/shared defaults, never discarded proxy values.
	cfg2 := loadProxyStallGuardConfig(t, catalog, "", `
stall_guard:
  threshold: 0.25
  max_nudges: 1
providers:
  optout-only:
    stall_guard:
      enabled: false
    models:
      - id: remote-on
        stall_guard:
          enabled: true
`)
	if !cfg2.StallGuardEnabled() {
		t.Fatal("StallGuardEnabled() = false with explicit local model opt-in")
	}
	got := StallGuardForProviderModelWithBase(cfg2, "optout-only", "remote-on", "")
	want := StallGuardPolicy{Enabled: true, Shadow: false, Threshold: 0.25, MaxNudges: 1, FromProxy: false}
	if got != want {
		t.Fatalf("explicit local model opt-in = %+v, want %+v", got, want)
	}
}

func TestProxyStallGuardAliasEffortAndLocalModelsMatching(t *testing.T) {
	catalog := &proxyDiscoveryCatalog{
		Providers: map[string]proxyDiscoveredProvider{
			"remote_only": {
				ID:     "remote_only",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "remote_only", LocalPrefix: "/ro/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled:   boolPtr(true),
						Threshold: float64Ptr(0.2),
						MaxNudges: intPtr(1),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID:               "deepseek-ai/DeepSeek-V4-Flash",
							Alias:            "deepseek-flash",
							ReasoningEfforts: []string{"low", "high"},
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Threshold: float64Ptr(0.45),
								MaxNudges: intPtr(2),
							},
						},
						{
							ID: "deepseek-ai/DeepSeek-V4-Flash-high",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Threshold: float64Ptr(0.75),
								MaxNudges: intPtr(3),
							},
						},
						{
							ID: "gpt-5.2",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Threshold: float64Ptr(0.6),
								MaxNudges: intPtr(2),
							},
						},
					},
				},
			},
			"local_models": {
				ID:     "local_models",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "local_models", LocalPrefix: "/lm/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type: ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled:   boolPtr(true),
						Threshold: float64Ptr(0.2),
						MaxNudges: intPtr(1),
					},
					Models: []proxyprofile.ClientModelEntry{
						{
							ID:               "deepseek-ai/DeepSeek-V4-Flash",
							Alias:            "remote-flash",
							ReasoningEfforts: []string{"low", "high"},
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Threshold: float64Ptr(0.4),
								MaxNudges: intPtr(2),
							},
						},
						{
							ID: "deepseek-ai/DeepSeek-V4-Flash-high",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(true),
								Threshold: float64Ptr(0.7),
								MaxNudges: intPtr(3),
							},
						},
						{
							// Colliding remote alias on an UNRELATED upstream ID.
							ID:    "deepseek-ai/DeepSeek-V4-Lite",
							Alias: "flash",
							StallGuard: &proxyprofile.ClientStallGuard{
								Enabled:   boolPtr(false),
								Threshold: float64Ptr(0.95),
								MaxNudges: intPtr(1),
							},
						},
					},
				},
			},
		},
	}

	local := `
providers:
  local_models:
    models:
      - id: deepseek-ai/DeepSeek-V4-Flash
        alias: flash
        reasoning_efforts: [low, high, max]
      - id: deepseek-ai/DeepSeek-V4-Flash
        alias: flash-custom
        stall_guard:
          max_nudges: 3
`
	cfg := loadProxyStallGuardConfig(t, catalog, "", local)

	// Local models list must NOT have picker rows added from remote models.
	lm := cfg.Providers["local_models"]
	for _, m := range lm.Models {
		if m == "remote-flash" || m == "deepseek-ai/DeepSeek-V4-Lite" {
			t.Fatalf("discovered models leaked into local picker list: %v", lm.Models)
		}
	}

	cases := []struct {
		name     string
		provider string
		model    string
		base     string
		want     StallGuardPolicy
	}{
		{
			name:     "discovered exact ID",
			provider: "remote_only",
			model:    "deepseek-ai/DeepSeek-V4-Flash",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.45, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "discovered exact alias",
			provider: "remote_only",
			model:    "deepseek-flash",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.45, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "discovered declared effort on alias",
			provider: "remote_only",
			model:    "deepseek-flash-low",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.45, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "discovered exact effort ID wins over declared effort",
			provider: "remote_only",
			model:    "deepseek-ai/DeepSeek-V4-Flash-high",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.75, MaxNudges: 3, FromProxy: true},
		},
		{
			name:     "discovered built-in effort variant falls back to base model",
			provider: "remote_only",
			model:    "gpt-5.2-high",
			base:     "gpt-5.2",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.6, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "discovered unlisted model inherits provider policy",
			provider: "remote_only",
			model:    "some-other-model",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.2, MaxNudges: 1, FromProxy: true},
		},
		{
			name:     "local alias matches via upstream ID not colliding remote alias",
			provider: "local_models",
			model:    "flash",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.4, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "local alias + effort matches remote exact upstream ID-effort",
			provider: "local_models",
			model:    "flash-high",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.7, MaxNudges: 3, FromProxy: true},
		},
		{
			name:     "local alias + effort matches remote declared effort",
			provider: "local_models",
			model:    "flash-low",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.4, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "local alias + extra local effort falls back to remote base upstream ID",
			provider: "local_models",
			model:    "flash-max",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.4, MaxNudges: 2, FromProxy: true},
		},
		{
			name:     "local model override merges with discovered upstream ID policy",
			provider: "local_models",
			model:    "flash-custom",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.4, MaxNudges: 3, FromProxy: true},
		},
		{
			name:     "replaced remote alias does NOT match discovered model policy",
			provider: "local_models",
			model:    "remote-flash",
			want:     StallGuardPolicy{Enabled: true, Threshold: 0.2, MaxNudges: 1, FromProxy: true},
		},
		{
			name:     "raw upstream ID still matches discovered model when local models present",
			provider: "local_models",
			model:    "deepseek-ai/DeepSeek-V4-Lite",
			want:     StallGuardPolicy{Enabled: false, Threshold: 0.95, MaxNudges: 1, FromProxy: false},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StallGuardForProviderModelWithBase(cfg, tc.provider, tc.model, tc.base)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestProxyStallGuardExcludedProvidersReceiveNothing(t *testing.T) {
	catalog := &proxyDiscoveryCatalog{
		Providers: map[string]proxyDiscoveredProvider{
			"openai": {
				ID:     "openai",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "openai", LocalPrefix: "/openai/", Profile: "openai"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type:       ProviderTypeOpenAI,
					StallGuard: &proxyprofile.ClientStallGuard{Enabled: boolPtr(true), MaxNudges: intPtr(3)},
				},
			},
			"gemini": {
				ID:     "gemini",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "gemini", LocalPrefix: "/gemini/", Profile: "gemini"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type:       ProviderTypeGemini,
					StallGuard: &proxyprofile.ClientStallGuard{Enabled: boolPtr(true), MaxNudges: intPtr(2)},
				},
			},
		},
	}

	// proxy.direct excludes openai; gemini still receives discovered policy.
	cfgDirect := loadProxyStallGuardConfig(t, catalog, "  direct: [openai]\n", "")
	if got := StallGuardForProviderModelWithBase(cfgDirect, "openai", "gpt-5.2", ""); got.Enabled || got.FromProxy || got.MaxNudges != DefaultStallGuardMaxNudges {
		t.Fatalf("proxy.direct provider received discovered policy: %+v", got)
	}
	if got := StallGuardForProviderModelWithBase(cfgDirect, "gemini", "gemini-2.5-pro", ""); !got.Enabled || !got.FromProxy || got.MaxNudges != 2 {
		t.Fatalf("non-direct provider missed discovered policy: %+v", got)
	}

	// proxy.providers allowlist omits gemini.
	cfgAllowlist := loadProxyStallGuardConfig(t, catalog, "  providers: [openai]\n", "")
	if got := StallGuardForProviderModelWithBase(cfgAllowlist, "gemini", "gemini-2.5-pro", ""); got.Enabled || got.FromProxy || got.MaxNudges != DefaultStallGuardMaxNudges {
		t.Fatalf("omitted provider received discovered policy: %+v", got)
	}
	if got := StallGuardForProviderModelWithBase(cfgAllowlist, "openai", "gpt-5.2", ""); !got.Enabled || !got.FromProxy || got.MaxNudges != 3 {
		t.Fatalf("allowlisted provider missed discovered policy: %+v", got)
	}
}

func TestProxyStallGuardNotPersistedBySave(t *testing.T) {
	catalog := &proxyDiscoveryCatalog{
		Providers: map[string]proxyDiscoveredProvider{
			"cdck_deepseek": {
				ID:     "cdck_deepseek",
				Family: "inference",
				Routes: []proxyDiscoveredRoute{{Name: "cdck_deepseek", LocalPrefix: "/ds/", Profile: "vllm"}},
				Config: &proxyprofile.ClientProviderConfig{
					Type:       ProviderTypeVLLM,
					StallGuard: &proxyprofile.ClientStallGuard{Enabled: boolPtr(true), Threshold: float64Ptr(0.5), MaxNudges: intPtr(2)},
				},
			},
		},
	}
	stubProxyDiscovery(t, func(_, _ string) (*proxyDiscoveryCatalog, error) { return catalog, nil })
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	source := "proxy:\n  url: https://proxy-save-sg.example.test\n  token: proxy-save-sg-token-0123456789\n  providers: [cdck_deepseek]\n"
	writeTestConfig(t, home, source)

	cfg, err := LoadWithoutCredentials()
	must.NoErr(t, err)
	if err := Save(cfg); err == nil || !strings.Contains(err.Error(), "materialized proxy") {
		t.Fatalf("Save must refuse materialized proxy config, got %v", err)
	}
	after, err := os.ReadFile(filepath.Join(home, "term-llm", "config.yaml"))
	if err != nil || string(after) != source {
		t.Fatalf("source config changed: %q (err=%v)", string(after), err)
	}
	// Even direct YAML marshaling of the provider's StallGuardOverride must not
	// emit discovered fields.
	out, err := yaml.Marshal(cfg.Providers["cdck_deepseek"].StallGuard)
	must.NoErr(t, err)
	if strings.TrimSpace(string(out)) != "{}" {
		t.Fatalf("marshaled StallGuardOverride leaked discovered fields: %q", string(out))
	}
}

func TestStallGuardClassifierAllowedForProxyPrivacyPrecedence(t *testing.T) {
	t.Setenv("TYPESAFE_API_KEY", "")
	t.Setenv("OPENAI_API_KEY", "")

	inferenceProvider := familyProvider("cdck_deepseek", "inference", familyRoute("cdck_deepseek", "vllm", "/ds/"))
	inferenceProvider.Config = &proxyprofile.ClientProviderConfig{
		Type:       ProviderTypeVLLM,
		StallGuard: &proxyprofile.ClientStallGuard{Enabled: boolPtr(true)},
	}
	typesafeProvider := familyProvider("typesafe", "classification", familyRoute("typesafe", "typesafe", "/ts/"))
	decisionsProvider := familyProvider("openai-decisions", "classification", familyRoute("openai-decisions", "openai-decisions", "/decisions/"))
	namedProvider := familyProvider("jev-work", "classification", familyRoute("work-route", "typesafe", "/work/"))

	cases := []struct {
		name       string
		env        map[string]string
		payload    proxyDiscoveryPayload
		proxyExtra string
		local      string
		want       bool
	}{
		{
			name: "allowed for applicable canonical proxy default",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			want: true,
		},
		{
			name: "allowed for applicable named proxy default",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider, namedProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "jev-work", Route: "work-route"}},
			},
			want: true,
		},
		{
			name: "refused when proxy has no default even with typesafe and named classifier granted",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider, namedProvider},
			},
			want: false,
		},
		{
			name: "refused for built-in typesafe default with local env key",
			env:  map[string]string{"TYPESAFE_API_KEY": "local-ts-key"},
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider},
			},
			want: false,
		},
		{
			name: "refused for locally configured classify.default_provider with local key",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider},
			},
			local: "classify:\n  default_provider: local-clf\n  providers:\n    local-clf:\n      type: openai\n      api_key: local-secret-key\n",
			want:  false,
		},
		{
			name: "local classify selector does not opt in even if it matches the proxy default",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "typesafe", Route: "typesafe"}},
			},
			local: "classify:\n  default_provider: typesafe\n",
			want:  false,
		},
		{
			name: "refused for mismatched local classify.default_provider even if granted on proxy",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			local: "classify:\n  default_provider: typesafe\n",
			want:  false,
		},
		{
			name: "refused when proxy default classifier is in proxy.direct with local key",
			env:  map[string]string{"OPENAI_API_KEY": "local-openai-key"},
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			proxyExtra: "  direct: [openai-decisions]\n",
			want:       false,
		},
		{
			name: "refused when proxy default classifier is excluded by proxy.providers allowlist",
			env:  map[string]string{"OPENAI_API_KEY": "local-openai-key"},
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			proxyExtra: "  providers: [cdck_deepseek]\n",
			want:       false,
		},
		{
			name: "allowed when local stall_guard.provider explicitly names local classifier with key",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider},
			},
			local: "stall_guard:\n  provider: local-clf\nclassify:\n  providers:\n    local-clf:\n      type: openai\n      api_key: local-secret-key\n",
			want:  true,
		},
		{
			name: "allowed when local stall_guard.provider explicitly names granted proxy classifier",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, namedProvider},
			},
			local: "stall_guard:\n  provider: jev-work\n",
			want:  true,
		},
		{
			name: "allowed when local stall_guard.provider names direct exception with local key",
			env:  map[string]string{"TYPESAFE_API_KEY": "local-ts-key"},
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider},
			},
			proxyExtra: "  direct: [typesafe]\n",
			local:      "stall_guard:\n  provider: typesafe\n",
			want:       true,
		},
		{
			name: "refused when explicit stall_guard.provider managed grant is revoked even with local env key",
			env:  map[string]string{"OPENAI_API_KEY": "local-openai-key"},
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider},
			},
			proxyExtra: "  providers: [cdck_deepseek, openai-decisions]\n",
			local:      "stall_guard:\n  provider: openai\n",
			want:       false,
		},
		{
			name: "refused when explicit stall_guard.provider is unknown",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			local: "stall_guard:\n  provider: does-not-exist\n",
			want:  false,
		},
		{
			name: "refused when explicit stall_guard.provider has no credentials",
			payload: proxyDiscoveryPayload{
				Providers: []proxyDiscoveredProvider{inferenceProvider, decisionsProvider},
				Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
			},
			local: "stall_guard:\n  provider: typesafe\n",
			want:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			cfg, _ := loadFamilyProxy(t, tc.payload, tc.proxyExtra, tc.local)
			if got := cfg.StallGuardClassifierAllowedForProxy(); got != tc.want {
				t.Fatalf("StallGuardClassifierAllowedForProxy() = %v, want %v", got, tc.want)
			}
		})
	}

	// Mutating Classify.DefaultProvider away from the retained proxy default must fail closed.
	t.Run("mutated DefaultProvider fails closed", func(t *testing.T) {
		payload := proxyDiscoveryPayload{
			Providers: []proxyDiscoveredProvider{inferenceProvider, typesafeProvider, decisionsProvider},
			Defaults:  map[string]proxyDiscoveredDefault{"classify": {Provider: "openai-decisions", Route: "openai-decisions"}},
		}
		cfg, _ := loadFamilyProxy(t, payload, "", "")
		if !cfg.StallGuardClassifierAllowedForProxy() {
			t.Fatal("expected initial proxy default to be allowed")
		}
		cfg.Classify.DefaultProvider = "typesafe"
		if cfg.StallGuardClassifierAllowedForProxy() {
			t.Fatal("mutated DefaultProvider was still allowed")
		}
	})
}

func TestModelConfigForProviderModelSharedMatcher(t *testing.T) {
	if _, ok := ModelConfigForProviderModel(nil, "custom", "foo"); ok {
		t.Fatal("nil config matched")
	}
	cfg := &Config{Providers: map[string]ProviderConfig{
		"empty": {},
		"custom": {
			Model: "  friendly-high  ",
			ModelConfigs: []ProviderModelConfig{
				{ID: "upstream/foo", Alias: "friendly", ReasoningEfforts: []string{"low", "high"}},
				{ID: "upstream/foo-high", Alias: "exact-high"},
			},
		},
	}}
	for _, tc := range []struct {
		name, provider, model, wantID string
		wantOK                        bool
	}{
		{"unknown provider", "missing", "friendly", "", false},
		{"empty provider models", "empty", "friendly", "", false},
		{"whitespace provider and empty model uses default", " custom ", "", "upstream/foo", true},
		{"exact upstream ID", "custom", "upstream/foo", "upstream/foo", true},
		{"exact alias", "custom", "friendly", "upstream/foo", true},
		{"declared effort on alias", "custom", "friendly-low", "upstream/foo", true},
		{"exact ID wins over declared effort", "custom", "upstream/foo-high", "upstream/foo-high", true},
		{"unlisted model", "custom", "other", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := ModelConfigForProviderModel(cfg, tc.provider, tc.model)
			if ok != tc.wantOK || got.ID != tc.wantID {
				t.Fatalf("ModelConfigForProviderModel(%q, %q) = (%q, %v), want (%q, %v)", tc.provider, tc.model, got.ID, ok, tc.wantID, tc.wantOK)
			}
		})
	}
}
