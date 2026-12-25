package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

// legacyClientModelEntry mirrors the pre-Phase-3 strict decoder (no stall_guard
// field, DisallowUnknownFields). Older clients fail discovery if any unknown
// model key leaks into the payload.
type legacyClientModelEntry struct {
	ID                     string   `json:"id,omitempty"`
	Alias                  string   `json:"alias,omitempty"`
	ContextWindow          int      `json:"context_window,omitempty"`
	MaxOutputTokens        int      `json:"max_output_tokens,omitempty"`
	ParseReasoning         *bool    `json:"parse_reasoning,omitempty"`
	IncludeReasoning       *bool    `json:"include_reasoning,omitempty"`
	ThinkingParam          string   `json:"thinking_param,omitempty"`
	ReasoningEfforts       []string `json:"reasoning_efforts,omitempty"`
	DefaultReasoningEffort string   `json:"default_reasoning_effort,omitempty"`
	VisionVia              string   `json:"vision_via,omitempty"`
}

func (m *legacyClientModelEntry) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var id string
		if err := json.Unmarshal(trimmed, &id); err != nil {
			return err
		}
		*m = legacyClientModelEntry{ID: id}
		return nil
	}
	type rawModel legacyClientModelEntry
	var obj rawModel
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&obj); err != nil {
		return err
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return io.ErrUnexpectedEOF
	}
	*m = legacyClientModelEntry(obj)
	return nil
}

type legacyDiscoveryPayload struct {
	Revision  int64 `json:"revision"`
	Providers []struct {
		ID     string                `json:"id"`
		Family string                `json:"family"`
		Routes []clientProviderRoute `json:"routes"`
		Config *struct {
			Type              providerspec.Type        `json:"type,omitempty"`
			Model             string                   `json:"model,omitempty"`
			Models            []legacyClientModelEntry `json:"models,omitempty"`
			ContextWindow     int                      `json:"context_window,omitempty"`
			MaxOutputTokens   int                      `json:"max_output_tokens,omitempty"`
			VLLMThinkingParam string                   `json:"vllm_thinking_param,omitempty"`
		} `json:"config,omitempty"`
	} `json:"providers"`
}

func boolPtr(v bool) *bool { return &v }

func TestStallGuardDiscoveryCapabilityNegotiationAndLegacyDecoder(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)

	yamlWithStallGuard := `type: vllm
model: CDCK/MoM
models:
  - id: CDCK/MoM
    alias: qwen-flash-next
    reasoning_efforts:
      - none
      - low
      - medium
      - xhigh
    default_reasoning_effort: xhigh
    stall_guard:
      enabled: true
      shadow: false
      threshold: 0.35
      max_nudges: 1
  - id: bare-guarded
    stall_guard:
      enabled: true
context_window: 300000
max_output_tokens: 30000
vllm_thinking_param: enable_thinking
headers:
  X-Discourse-AI-Site: sam
stall_guard:
  enabled: true
  shadow: true
  threshold: 0.25
  max_nudges: 2
`

	configure(t, s, Config{
		Routes: []Route{
			{Name: "cdck_mom", LocalPrefix: "/cdck_mom/", Upstream: "https://cdck.example.test/v1", Enabled: true},
		},
	}, nil)
	proxyResponse[map[string]any](t, adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "cdck_mom",
		"yaml":     yamlWithStallGuard,
	}, cookie, csrf), http.StatusOK)

	token := caller(t, s, "cdck_mom")

	fetchRaw := func(capHeader string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/_proxy/client/v2/providers", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		if capHeader != "" {
			req.Header.Set(proxyprofile.ClassificationDiscoveryHeader, capHeader)
		}
		rr := webtest.Serve(s.ServeHTTP, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("discovery cap=%q status=%d: %s", capHeader, rr.Code, rr.Body.String())
		}
		if !slices.Contains(rr.Header().Values("Vary"), proxyprofile.ClassificationDiscoveryHeader) {
			t.Fatalf("discovery missing Vary %s: %v", proxyprofile.ClassificationDiscoveryHeader, rr.Header().Values("Vary"))
		}
		return rr
	}

	assertLegacy := func(t *testing.T, capHeader string) {
		t.Helper()
		rr := fetchRaw(capHeader)
		body := rr.Body.String()
		if strings.Contains(body, "stall_guard") {
			t.Fatalf("legacy discovery (cap=%q) leaked stall_guard: %s", capHeader, body)
		}
		if strings.Contains(body, "headers") || strings.Contains(body, "X-Discourse-AI-Site") {
			t.Fatalf("legacy discovery (cap=%q) leaked headers: %s", capHeader, body)
		}

		// Must decode cleanly with the pre-Phase-3 strict model decoder.
		var legacy legacyDiscoveryPayload
		if err := json.Unmarshal(rr.Body.Bytes(), &legacy); err != nil {
			t.Fatalf("legacy strict model decoder failed (cap=%q): %v\nbody: %s", capHeader, err, body)
		}
		if len(legacy.Providers) != 1 || legacy.Providers[0].ID != "cdck_mom" || legacy.Providers[0].Config == nil {
			t.Fatalf("legacy discovery lost provider or config: %+v", legacy.Providers)
		}
		if len(legacy.Providers[0].Config.Models) != 2 || legacy.Providers[0].Config.Models[1].ID != "bare-guarded" {
			t.Fatalf("legacy discovery lost models: %+v", legacy.Providers[0].Config.Models)
		}

		// Verify bare-guarded marshalled back as a plain JSON string, not an object.
		var rawModels struct {
			Providers []struct {
				Config struct {
					Models []json.RawMessage `json:"models"`
				} `json:"config"`
			} `json:"providers"`
		}
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &rawModels), "decode raw models")
		if got := string(bytes.TrimSpace(rawModels.Providers[0].Config.Models[1])); got != `"bare-guarded"` {
			t.Fatalf("bare-guarded in legacy discovery = %s, want plain string %q", got, "bare-guarded")
		}
	}

	assertCapable := func(t *testing.T, capHeader string) {
		t.Helper()
		rr := fetchRaw(capHeader)
		body := rr.Body.String()
		if strings.Contains(body, "headers") || strings.Contains(body, "X-Discourse-AI-Site") {
			t.Fatalf("capable discovery (cap=%q) leaked headers: %s", capHeader, body)
		}
		var out struct {
			Providers []clientProviderInfo `json:"providers"`
		}
		must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &out), "decode capable discovery")
		if len(out.Providers) != 1 || out.Providers[0].Config == nil {
			t.Fatalf("capable discovery missing provider config: %+v", out.Providers)
		}
		cfg := out.Providers[0].Config
		if cfg.StallGuard == nil || cfg.StallGuard.Enabled == nil || !*cfg.StallGuard.Enabled ||
			cfg.StallGuard.Shadow == nil || !*cfg.StallGuard.Shadow ||
			cfg.StallGuard.Threshold == nil || *cfg.StallGuard.Threshold != 0.25 ||
			cfg.StallGuard.MaxNudges == nil || *cfg.StallGuard.MaxNudges != 2 {
			t.Fatalf("capable discovery provider stall_guard mismatch: %+v", cfg.StallGuard)
		}
		if len(cfg.Models) != 2 {
			t.Fatalf("capable discovery models count = %d, want 2", len(cfg.Models))
		}
		m0 := cfg.Models[0].StallGuard
		if m0 == nil || m0.Enabled == nil || !*m0.Enabled || m0.Shadow == nil || *m0.Shadow ||
			m0.Threshold == nil || *m0.Threshold != 0.35 || m0.MaxNudges == nil || *m0.MaxNudges != 1 {
			t.Fatalf("capable discovery model[0] stall_guard mismatch: %+v", m0)
		}
		m1 := cfg.Models[1].StallGuard
		if m1 == nil || m1.Enabled == nil || !*m1.Enabled {
			t.Fatalf("capable discovery model[1] stall_guard mismatch: %+v", m1)
		}
	}

	// Alternate capable and legacy requests against the exact same snapshot.
	assertCapable(t, proxyprofile.StallGuardDiscoveryCapability)
	assertLegacy(t, "")
	assertCapable(t, proxyprofile.ClassificationDiscoveryCapability+", "+proxyprofile.StallGuardDiscoveryCapability)
	assertLegacy(t, proxyprofile.ClassificationDiscoveryCapability)
	assertCapable(t, proxyprofile.StallGuardDiscoveryCapability)

	// Stored snapshot must never have been mutated by AdvertisedFor projections.
	stored := s.snap.config.Providers["cdck_mom"].Client
	if stored == nil || stored.Headers["X-Discourse-AI-Site"] != "sam" ||
		stored.StallGuard == nil || len(stored.Models) != 2 ||
		stored.Models[0].StallGuard == nil || stored.Models[1].StallGuard == nil {
		t.Fatalf("discovery mutated stored snapshot client config: %+v", stored)
	}
}

func TestStallGuardOnlyConfigDoesNotDropProviderForLegacyClient(t *testing.T) {
	s := testService(t)
	configure(t, s, Config{
		Providers: map[string]Provider{
			"guard_only": {
				Label: "Guard Only",
				Client: &proxyprofile.ClientProviderConfig{
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled: boolPtr(true),
						Shadow:  boolPtr(true),
					},
				},
			},
			"guard_and_headers": {
				Label: "Guard And Headers",
				Client: &proxyprofile.ClientProviderConfig{
					Headers: map[string]string{"X-Site": "sam"},
					StallGuard: &proxyprofile.ClientStallGuard{
						Enabled: boolPtr(true),
					},
				},
			},
		},
		Routes: []Route{
			{Name: "guard_only", Provider: "guard_only", LocalPrefix: "/guard_only/", Upstream: "https://g1.example.test/v1", Enabled: true},
			{Name: "guard_and_headers", Provider: "guard_and_headers", LocalPrefix: "/guard_and_headers/", Upstream: "https://g2.example.test/v1", Enabled: true},
		},
	}, nil)
	token := caller(t, s, "guard_only", "guard_and_headers")

	// Legacy client sees both providers and their routes with nil config (not dropped).
	reqLegacy := httptest.NewRequest(http.MethodGet, "/_proxy/client/v2/providers", nil)
	reqLegacy.Header.Set("Authorization", "Bearer "+token)
	rrLegacy := webtest.Serve(s.ServeHTTP, reqLegacy)
	webtest.Status(t, rrLegacy, http.StatusOK, "legacy")
	if strings.Contains(rrLegacy.Body.String(), "stall_guard") || strings.Contains(rrLegacy.Body.String(), `"headers"`) || strings.Contains(rrLegacy.Body.String(), "X-Site") {
		t.Fatalf("legacy leaked restricted fields: %s", rrLegacy.Body.String())
	}
	var legacyOut struct {
		Providers []clientProviderInfo `json:"providers"`
	}
	must.NoErr(t, json.Unmarshal(rrLegacy.Body.Bytes(), &legacyOut), "decode legacy")
	if len(legacyOut.Providers) != 2 {
		t.Fatalf("legacy dropped providers: got %d, want 2 (%+v)", len(legacyOut.Providers), legacyOut.Providers)
	}
	for _, p := range legacyOut.Providers {
		if p.Config != nil || len(p.Routes) != 1 {
			t.Fatalf("legacy provider %s unexpected config/routes: %+v", p.ID, p)
		}
	}

	// Capable client sees stall_guard on both providers and still no headers.
	reqCap := httptest.NewRequest(http.MethodGet, "/_proxy/client/v2/providers", nil)
	reqCap.Header.Set("Authorization", "Bearer "+token)
	reqCap.Header.Set(proxyprofile.ClassificationDiscoveryHeader, proxyprofile.StallGuardDiscoveryCapability)
	rrCap := webtest.Serve(s.ServeHTTP, reqCap)
	webtest.Status(t, rrCap, http.StatusOK, "capable")
	if strings.Contains(rrCap.Body.String(), `"headers"`) || strings.Contains(rrCap.Body.String(), "X-Site") {
		t.Fatalf("capable leaked headers: %s", rrCap.Body.String())
	}
	var capOut struct {
		Providers []clientProviderInfo `json:"providers"`
	}
	must.NoErr(t, json.Unmarshal(rrCap.Body.Bytes(), &capOut), "decode capable")
	if len(capOut.Providers) != 2 {
		t.Fatalf("capable provider count = %d, want 2", len(capOut.Providers))
	}
	for _, p := range capOut.Providers {
		if p.Config == nil || p.Config.StallGuard == nil || p.Config.StallGuard.Enabled == nil || !*p.Config.StallGuard.Enabled {
			t.Fatalf("capable provider %s missing stall_guard: %+v", p.ID, p.Config)
		}
	}
}

func TestStallGuardPreservesHealthFingerprintAndGrantAuthority(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()

	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	r := route("cdck_mom", "/cdck_mom/", up.URL+"/v1/", "X-Caller-Key", "one")
	configure(t, s, Config{
		Routes: []Route{r},
		Providers: map[string]Provider{
			"cdck_mom": {
				Label: "CDCK MoM",
				Client: &proxyprofile.ClientProviderConfig{
					Type:            providerspec.TypeVLLM,
					Model:           "CDCK/MoM",
					ContextWindow:   300000,
					MaxOutputTokens: 30000,
					Headers:         map[string]string{"X-Discourse-AI-Site": "sam"},
				},
			},
		},
	}, map[string]material{"one": {Value: "one"}})
	token := caller(t, s, "cdck_mom")

	beforeRoute := s.snap.routeByName("cdck_mom")
	beforeFP := beforeRoute.healthFingerprint
	beforeAuth := beforeRoute.authority

	// Adding provider and model stall_guard must not change healthFingerprint or grant authority.
	withGuard := `type: vllm
model: CDCK/MoM
models:
  - id: CDCK/MoM
    alias: qwen-flash-next
    stall_guard:
      enabled: true
      shadow: false
      threshold: 0.35
      max_nudges: 2
context_window: 300000
max_output_tokens: 30000
headers:
  X-Discourse-AI-Site: sam
stall_guard:
  enabled: true
  shadow: true
  threshold: 0.2
  max_nudges: 1
`
	proxyResponse[map[string]any](t, adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "cdck_mom",
		"yaml":     withGuard,
	}, cookie, csrf), http.StatusOK)

	afterRoute := s.snap.routeByName("cdck_mom")
	if afterRoute.healthFingerprint != beforeFP {
		t.Fatalf("stall_guard edit changed healthFingerprint: before=%s after=%s", beforeFP, afterRoute.healthFingerprint)
	}
	if afterRoute.authority != beforeAuth {
		t.Fatalf("stall_guard edit changed grant authority: before=%s after=%s", beforeAuth, afterRoute.authority)
	}

	// Existing caller grant continues to work without re-approval.
	req := httptest.NewRequest(http.MethodPost, "/cdck_mom/chat/completions", strings.NewReader("{}"))
	req.Header.Set("X-Caller-Key", "Local "+token)
	rr := webtest.Serve(s.ServeHTTP, req)
	if rr.Code != http.StatusNoContent || hits.Load() != 1 {
		t.Fatalf("forward after stall_guard edit = %d hits=%d: %s", rr.Code, hits.Load(), rr.Body.String())
	}

	// Sanity check: changing an upstream header DOES change healthFingerprint.
	withChangedHeader := strings.ReplaceAll(withGuard, "X-Discourse-AI-Site: sam", "X-Discourse-AI-Site: other")
	proxyResponse[map[string]any](t, adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "cdck_mom",
		"yaml":     withChangedHeader,
	}, cookie, csrf), http.StatusOK)
	if s.snap.routeByName("cdck_mom").healthFingerprint == beforeFP {
		t.Fatal("expected upstream header change to alter healthFingerprint")
	}
}

func TestStallGuardStorageRestartExportImportAndParseRoundTrip(t *testing.T) {
	dir := t.TempDir()
	adminFile := filepath.Join(dir, "admin-token")
	must.NoErr(t, os.WriteFile(adminFile, []byte(strings.Repeat("a", 64)), 0o600))
	opts := Options{
		StateDir:       filepath.Join(dir, "state"),
		AdminTokenFile: adminFile,
		Auth:           "token",
	}
	s, err := Open(opts)
	must.NoErr(t, err, "open service")
	cookie, csrf := loginAdmin(t, s)

	// Explicitly exercise false and zero pointer overrides so omitempty/pointer semantics are tested end-to-end.
	configYAML := `type: vllm
model: CDCK/MoM
models:
  - id: CDCK/MoM
    alias: qwen-flash-next
    stall_guard:
      enabled: true
      shadow: false
      threshold: 0.35
      max_nudges: 2
  - id: bare-off
    stall_guard:
      enabled: false
      threshold: 0
context_window: 300000
max_output_tokens: 30000
vllm_thinking_param: enable_thinking
headers:
  X-Discourse-AI-Site: sam
stall_guard:
  enabled: false
  shadow: false
  threshold: 0
  max_nudges: 1
`
	configure(t, s, Config{
		Routes: []Route{
			{Name: "cdck_mom", LocalPrefix: "/cdck_mom/", Upstream: "https://cdck.example.test/v1", Enabled: true},
		},
	}, nil)
	proxyResponse[map[string]any](t, adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "cdck_mom",
		"yaml":     configYAML,
	}, cookie, csrf), http.StatusOK)

	assertClientConfig := func(t *testing.T, label string, cfg *proxyprofile.ClientProviderConfig) {
		t.Helper()
		if cfg == nil {
			t.Fatalf("%s: nil ClientProviderConfig", label)
		}
		if cfg.StallGuard == nil {
			t.Fatalf("%s: nil provider stall_guard", label)
		}
		if cfg.StallGuard.Enabled == nil || *cfg.StallGuard.Enabled != false {
			t.Fatalf("%s: provider stall_guard.enabled = %v, want false", label, cfg.StallGuard.Enabled)
		}
		if cfg.StallGuard.Shadow == nil || *cfg.StallGuard.Shadow != false {
			t.Fatalf("%s: provider stall_guard.shadow = %v, want false", label, cfg.StallGuard.Shadow)
		}
		if cfg.StallGuard.Threshold == nil || *cfg.StallGuard.Threshold != 0 {
			t.Fatalf("%s: provider stall_guard.threshold = %v, want 0", label, cfg.StallGuard.Threshold)
		}
		if cfg.StallGuard.MaxNudges == nil || *cfg.StallGuard.MaxNudges != 1 {
			t.Fatalf("%s: provider stall_guard.max_nudges = %v, want 1", label, cfg.StallGuard.MaxNudges)
		}
		if len(cfg.Models) != 2 {
			t.Fatalf("%s: models len = %d, want 2", label, len(cfg.Models))
		}
		m0 := cfg.Models[0].StallGuard
		if m0 == nil || m0.Enabled == nil || !*m0.Enabled || m0.Shadow == nil || *m0.Shadow ||
			m0.Threshold == nil || *m0.Threshold != 0.35 || m0.MaxNudges == nil || *m0.MaxNudges != 2 {
			t.Fatalf("%s: model[0] stall_guard mismatch: %+v", label, m0)
		}
		m1 := cfg.Models[1].StallGuard
		if m1 == nil || m1.Enabled == nil || *m1.Enabled != false || m1.Threshold == nil || *m1.Threshold != 0 {
			t.Fatalf("%s: model[1] stall_guard mismatch: %+v", label, m1)
		}
	}

	// 1. Verify persisted UI state and export YAML before restart.
	stateBefore := proxyResponse[struct {
		Providers []adminProviderInfo `json:"providers"`
	}](t, adminRequest(s, http.MethodGet, "state", nil, cookie, csrf), http.StatusOK)
	if len(stateBefore.Providers) != 1 {
		t.Fatalf("state providers = %d, want 1", len(stateBefore.Providers))
	}
	assertClientConfig(t, "state before restart", stateBefore.Providers[0].Config)

	exportRec := adminRequest(s, http.MethodGet, "export", nil, cookie, csrf)
	webtest.Status(t, exportRec, http.StatusOK, "export")
	exportedYAML := exportRec.Body.String()
	if !strings.Contains(exportedYAML, "stall_guard:") || !strings.Contains(exportedYAML, "enabled: false") {
		t.Fatalf("export missing stall_guard or explicit false:\n%s", exportedYAML)
	}

	// 2. Restart UI service on the same SQLite StateDir and read back stored JSON.
	must.NoErr(t, s.Close(), "close service")
	reopened, err := Open(opts)
	must.NoErr(t, err, "reopen service after restart")
	defer reopened.Close()
	assertClientConfig(t, "reopened sqlite snapshot", reopened.snap.config.Providers["cdck_mom"].Client)
	reCookie, reCSRF := loginAdmin(t, reopened)
	stateAfter := proxyResponse[struct {
		Providers []adminProviderInfo `json:"providers"`
	}](t, adminRequest(reopened, http.MethodGet, "state", nil, reCookie, reCSRF), http.StatusOK)
	assertClientConfig(t, "state after restart", stateAfter.Providers[0].Config)

	// 3. File-mode reload from exported YAML preserves all false/zero stall_guard fields.
	cfgFile := filepath.Join(dir, "proxy.yaml")
	must.NoErr(t, os.WriteFile(cfgFile, []byte(exportedYAML), 0o600))
	fileSvc, err := Open(Options{
		StateDir:       filepath.Join(dir, "file-state"),
		AdminTokenFile: adminFile,
		ConfigFile:     cfgFile,
		Auth:           "token",
	})
	must.NoErr(t, err, "file-mode open from export failed")
	defer fileSvc.Close()
	assertClientConfig(t, "file-mode loaded export", fileSvc.snap.config.Providers["cdck_mom"].Client)

	// 4. Import exported YAML into a fresh UI-mode proxy through preview + commit.
	fresh := testService(t)
	freshCookie, freshCSRF := loginAdmin(t, fresh)
	preview, commitReq := previewImport(t, fresh, freshCookie, freshCSRF, "merge", exportedYAML)
	if !slices.Contains(preview.Added, "Provider: cdck_mom") || !slices.Contains(preview.Added, "Route: cdck_mom") {
		t.Fatalf("unexpected import preview: %+v", preview)
	}
	webtest.Status(t, adminRequest(fresh, http.MethodPost, "import", commitReq, freshCookie, freshCSRF), http.StatusOK, "import commit")
	assertClientConfig(t, "imported ui snapshot", fresh.snap.config.Providers["cdck_mom"].Client)

	// 5. Clean pasted YAML (/provider-config/parse) keeps stall_guard for both bare and wrapped forms
	// (verifying allowedProviderMappingKeys does not treat "stall_guard" as a provider name).
	bare := proxyResponse[proxyprofile.ParsedTermLLMProvider](t, adminRequest(fresh, http.MethodPost, "provider-config/parse", map[string]any{
		"yaml": "stall_guard:\n  enabled: true\n  shadow: true\n",
	}, freshCookie, freshCSRF), http.StatusOK)
	if bare.Name != "" || bare.Config.StallGuard == nil ||
		bare.Config.StallGuard.Enabled == nil || !*bare.Config.StallGuard.Enabled ||
		bare.Config.StallGuard.Shadow == nil || !*bare.Config.StallGuard.Shadow {
		t.Fatalf("bare stall_guard parse failed: %+v", bare)
	}
	wrapped := proxyResponse[proxyprofile.ParsedTermLLMProvider](t, adminRequest(fresh, http.MethodPost, "provider-config/parse", map[string]any{
		"yaml": "my_vllm:\n  stall_guard:\n    enabled: true\n    threshold: 0.4\n",
	}, freshCookie, freshCSRF), http.StatusOK)
	if wrapped.Name != "my_vllm" || wrapped.Config.StallGuard == nil ||
		wrapped.Config.StallGuard.Enabled == nil || !*wrapped.Config.StallGuard.Enabled ||
		wrapped.Config.StallGuard.Threshold == nil || *wrapped.Config.StallGuard.Threshold != 0.4 {
		t.Fatalf("wrapped stall_guard parse failed: %+v", wrapped)
	}
}
