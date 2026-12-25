package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func loadCDCKMoMFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "proxyprofile", "testdata", "cdck_mom.yml"))
	must.NoErr(t, err, "read acceptance fixture")
	return strings.TrimRight(string(b), "\n")
}

func rawAdminRequest(s *Service, method, path, body string, cookie *http.Cookie, csrf string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://localhost/_proxy/api/"+path, strings.NewReader(body))
	req.Header.Set("Origin", "http://localhost")
	req.Header.Set("Content-Type", "application/json")
	if csrf != "" {
		req.Header.Set("X-CSRF-Token", csrf)
	}
	if cookie != nil {
		req.AddCookie(cookie)
	}
	rr := webtest.Serve(s.ServeHTTP, req)
	return rr
}

func TestProviderConfigSchemaEndpoint(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)

	rr := adminRequest(s, http.MethodGet, "provider-config/schema", nil, cookie, csrf)
	webtest.Status(t, rr, http.StatusOK, "schema")

	var catalog struct {
		Fields []struct {
			Path      string   `json:"path"`
			Scope     string   `json:"scope"`
			Kind      string   `json:"kind"`
			Category  string   `json:"category"`
			Primary   bool     `json:"primary"`
			ProxyOnly bool     `json:"proxy_only"`
			Tristate  bool     `json:"tristate"`
			Min       *float64 `json:"min"`
			Max       *float64 `json:"max"`
			Values    []string `json:"values"`
		} `json:"fields"`
		Limits struct {
			Models           int `json:"models"`
			ReasoningEfforts int `json:"reasoning_efforts"`
			Headers          int `json:"headers"`
		} `json:"limits"`
		EffortSuggestions []string `json:"effort_suggestions"`
		ProviderTypes     []string `json:"provider_types"`
		OwnLoopTypes      []string `json:"own_loop_types"`
	}
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &catalog), "decode schema")
	if len(catalog.Fields) == 0 {
		t.Fatal("schema returned no fields")
	}
	if catalog.Limits.Models <= 0 || catalog.Limits.ReasoningEfforts <= 0 || catalog.Limits.Headers <= 0 {
		t.Fatalf("invalid limits: %+v", catalog.Limits)
	}
	if len(catalog.EffortSuggestions) == 0 || len(catalog.ProviderTypes) == 0 || len(catalog.OwnLoopTypes) == 0 {
		t.Fatalf("missing catalog metadata lists: efforts=%v types=%v ownLoop=%v", catalog.EffortSuggestions, catalog.ProviderTypes, catalog.OwnLoopTypes)
	}

	byKey := make(map[string]struct {
		Primary   bool
		ProxyOnly bool
		Kind      string
	}, len(catalog.Fields))
	for _, f := range catalog.Fields {
		if f.Path == "models" {
			t.Fatal("schema must not expose a top-level models row")
		}
		byKey[f.Scope+":"+f.Path] = struct {
			Primary   bool
			ProxyOnly bool
			Kind      string
		}{f.Primary, f.ProxyOnly, f.Kind}
	}
	for _, key := range []string{
		"provider:type",
		"provider:model",
		"provider:context_window",
		"provider:max_output_tokens",
		"provider:headers",
		"provider:stall_guard.enabled",
		"model:id",
		"model:alias",
		"model:reasoning_efforts",
		"model:default_reasoning_effort",
		"model:stall_guard.enabled",
	} {
		entry, ok := byKey[key]
		if !ok || !entry.Primary {
			t.Errorf("field %s missing or not primary: ok=%v entry=%+v", key, ok, entry)
		}
	}
	if !byKey["provider:headers"].ProxyOnly {
		t.Error("provider:headers must have proxy_only=true")
	}
	if entry, ok := byKey["provider:vllm_thinking_param"]; !ok || entry.Primary {
		t.Errorf("provider:vllm_thinking_param must exist and not be primary: ok=%v entry=%+v", ok, entry)
	}

	// Wrong methods are rejected.
	if bad := adminRequest(s, http.MethodPost, "provider-config/schema", map[string]any{}, cookie, csrf); bad.Code != http.StatusNotFound {
		t.Fatalf("POST schema = %d, want 404", bad.Code)
	}

	// Read-only file mode still serves schema.
	s.opts.ConfigFile = "operator-managed"
	webtest.Status(t, adminRequest(s, http.MethodGet, "provider-config/schema", nil, cookie, csrf), http.StatusOK, "file-mode schema")
}

func TestProviderConfigValidateEndpoint(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	fixture := loadCDCKMoMFixture(t)
	startRev := s.snap.revision

	assertAllResponseKeys := func(t *testing.T, body []byte) map[string]json.RawMessage {
		t.Helper()
		var raw map[string]json.RawMessage
		must.NoErr(t, json.Unmarshal(body, &raw), "decode raw response")
		for _, k := range []string{"config", "config_yaml", "advertised", "advertised_yaml"} {
			if _, ok := raw[k]; !ok {
				t.Fatalf("response missing required key %q: %s", k, string(body))
			}
		}
		return raw
	}

	// 1. Validate fixture via {yaml}.
	yamlRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"yaml": fixture}, cookie, csrf)
	webtest.Status(t, yamlRec, http.StatusOK, "validate yaml")
	assertAllResponseKeys(t, yamlRec.Body.Bytes())
	var yamlRes providerplan.ClientConfigValidation
	must.NoErr(t, json.Unmarshal(yamlRec.Body.Bytes(), &yamlRes), "decode validate yaml response")
	if yamlRes.ConfigYAML != fixture {
		t.Fatalf("canonical config_yaml mismatch:\ngot:\n%s\nwant:\n%s", yamlRes.ConfigYAML, fixture)
	}
	if yamlRes.Advertised == nil || len(yamlRes.Advertised.Headers) != 0 {
		t.Fatalf("advertised must drop headers: %+v", yamlRes.Advertised)
	}
	if strings.Contains(yamlRes.AdvertisedYAML, "headers") || strings.Contains(yamlRes.AdvertisedYAML, "X-Discourse-AI-Site") {
		t.Fatalf("advertised_yaml leaked headers:\n%s", yamlRes.AdvertisedYAML)
	}

	// 2. Validate same fixture via {config} -> identical canonical YAML and advertised projection.
	cfgRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"config": yamlRes.Config}, cookie, csrf)
	webtest.Status(t, cfgRec, http.StatusOK, "validate config")
	assertAllResponseKeys(t, cfgRec.Body.Bytes())
	var cfgRes providerplan.ClientConfigValidation
	must.NoErr(t, json.Unmarshal(cfgRec.Body.Bytes(), &cfgRes), "decode validate config response")
	if cfgRes.ConfigYAML != fixture {
		t.Fatalf("JSON->YAML canonical mismatch:\ngot:\n%s\nwant:\n%s", cfgRes.ConfigYAML, fixture)
	}
	if cfgRes.AdvertisedYAML != yamlRes.AdvertisedYAML {
		t.Fatalf("JSON->advertised_yaml mismatch:\ngot:\n%s\nwant:\n%s", cfgRes.AdvertisedYAML, yamlRes.AdvertisedYAML)
	}

	// 3. Headers-only config: advertised is JSON null, advertised_yaml is "", all 4 keys present.
	hdrRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{
		"yaml": "headers:\n  X-Discourse-AI-Site: sam\n",
	}, cookie, csrf)
	webtest.Status(t, hdrRec, http.StatusOK, "headers-only validate")
	hdrRaw := assertAllResponseKeys(t, hdrRec.Body.Bytes())
	if string(bytes.TrimSpace(hdrRaw["advertised"])) != "null" {
		t.Fatalf("headers-only advertised = %s, want null", hdrRaw["advertised"])
	}
	if string(bytes.TrimSpace(hdrRaw["advertised_yaml"])) != `""` {
		t.Fatalf("headers-only advertised_yaml = %s, want empty string", hdrRaw["advertised_yaml"])
	}

	// 4. Empty YAML and empty JSON object {} are valid and produce advertised: null, all 4 keys present.
	for _, body := range []string{`{"yaml":""}`, `{"yaml":"   \n"}`, `{"config":{}}`} {
		rec := rawAdminRequest(s, http.MethodPost, "provider-config/validate", body, cookie, csrf)
		if rec.Code != http.StatusOK {
			t.Fatalf("empty input %s = %d: %s", body, rec.Code, rec.Body.String())
		}
		raw := assertAllResponseKeys(t, rec.Body.Bytes())
		if string(bytes.TrimSpace(raw["config"])) != "{}" ||
			string(bytes.TrimSpace(raw["config_yaml"])) != `""` ||
			string(bytes.TrimSpace(raw["advertised"])) != "null" ||
			string(bytes.TrimSpace(raw["advertised_yaml"])) != `""` {
			t.Fatalf("empty input %s unexpected response: %s", body, rec.Body.String())
		}
	}

	// 5. Preview uses AdvertisedFor with stall-guard enabled: stall_guard stays, headers drop.
	sgYAML := fixture + "\nstall_guard:\n  enabled: true\n  shadow: true\n  threshold: 0.25\n  max_nudges: 2\n"
	sgRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"yaml": sgYAML}, cookie, csrf)
	webtest.Status(t, sgRec, http.StatusOK, "stall_guard validate")
	var sgRes providerplan.ClientConfigValidation
	must.NoErr(t, json.Unmarshal(sgRec.Body.Bytes(), &sgRes), "decode stall_guard response")
	if sgRes.Advertised == nil || sgRes.Advertised.StallGuard == nil ||
		sgRes.Advertised.StallGuard.Enabled == nil || !*sgRes.Advertised.StallGuard.Enabled ||
		sgRes.Advertised.StallGuard.Shadow == nil || !*sgRes.Advertised.StallGuard.Shadow {
		t.Fatalf("preview advertised dropped stall_guard: %+v", sgRes.Advertised)
	}
	if !strings.Contains(sgRes.AdvertisedYAML, "stall_guard:") || strings.Contains(sgRes.AdvertisedYAML, "headers:") {
		t.Fatalf("unexpected stall_guard advertised_yaml:\n%s", sgRes.AdvertisedYAML)
	}

	// 6. Invalid envelopes, strict JSON checks, forbidden fields, and field errors.
	type errCase struct {
		name         string
		body         string
		wantPath     string
		forbidSubstr string
		noPath       bool
	}
	for _, tc := range []errCase{
		{name: "both yaml and config", body: `{"yaml":"model: a","config":{"model":"a"}}`, noPath: true},
		{name: "both null yaml and empty config", body: `{"yaml":null,"config":{}}`, noPath: true},
		{name: "neither provided", body: `{}`, noPath: true},
		{name: "null body", body: `null`, noPath: true},
		{name: "config null", body: `{"config":null}`, noPath: true},
		{name: "yaml null", body: `{"yaml":null}`, noPath: true},
		{name: "yaml wrong type", body: `{"yaml":123}`, noPath: true},
		{name: "config array", body: `{"config":[]}`, noPath: true},
		{name: "config string", body: `{"config":"model"}`, noPath: true},
		{name: "unknown envelope key", body: `{"yaml":"","extra":true}`, noPath: true},
		{name: "trailing JSON", body: `{"config":{}}{"config":{}}`, noPath: true},
		{name: "invalid YAML syntax", body: `{"yaml":"model: [unterminated"}`, noPath: true},
		{name: "unknown YAML field", body: `{"yaml":"not_a_real_field: 1"}`, noPath: true},
		{name: "unknown JSON field", body: `{"config":{"not_a_real_field":1}}`, noPath: true},
		{name: "duplicate JSON key", body: `{"config":{"model":"a","model":"b"}}`, noPath: true},
		{name: "forbidden api_key in config", body: `{"config":{"api_key":"sk-secret-must-not-echo"}}`, forbidSubstr: "sk-secret-must-not-echo"},
		{name: "forbidden base_url in config", body: `{"config":{"base_url":"https://internal.secret.local"}}`, forbidSubstr: "internal.secret.local"},
		{name: "forbidden enabled in config", body: `{"config":{"enabled":true}}`},
		{name: "field error threshold via config", body: `{"config":{"stall_guard":{"threshold":1.5}}}`, wantPath: "stall_guard.threshold"},
		{name: "field error max_nudges via yaml", body: `{"yaml":"stall_guard:\n  max_nudges: 5\n"}`, wantPath: "stall_guard.max_nudges"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := rawAdminRequest(s, http.MethodPost, "provider-config/validate", tc.body, cookie, csrf)
			webtest.Status(t, rec, http.StatusBadRequest)
			var errResp struct {
				Error string `json:"error"`
				Path  string `json:"path"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &errResp); err != nil {
				t.Fatalf("invalid error JSON: %v (%s)", err, rec.Body.String())
			}
			if errResp.Error == "" {
				t.Fatalf("empty error message: %s", rec.Body.String())
			}
			if tc.wantPath != "" && errResp.Path != tc.wantPath {
				t.Fatalf("path = %q, want %q (body: %s)", errResp.Path, tc.wantPath, rec.Body.String())
			}
			if tc.noPath && errResp.Path != "" {
				t.Fatalf("unexpected path %q in %s", errResp.Path, rec.Body.String())
			}
			if tc.forbidSubstr != "" && strings.Contains(rec.Body.String(), tc.forbidSubstr) {
				t.Fatalf("response echoed sensitive rejected value %q: %s", tc.forbidSubstr, rec.Body.String())
			}
		})
	}

	// 7. Non-JSON Content-Type rejected with 415.
	req := httptest.NewRequest(http.MethodPost, "http://localhost/_proxy/api/provider-config/validate", strings.NewReader(`{"config":{}}`))
	req.Header.Set("Origin", "http://localhost")
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("X-CSRF-Token", csrf)
	req.AddCookie(cookie)
	rr := webtest.Serve(s.ServeHTTP, req)
	webtest.Status(t, rr, http.StatusUnsupportedMediaType, "non-JSON Content-Type")

	// 8. 64 KiB YAML cap enforced on input YAML and canonical marshalled YAML, not JSON whitespace overhead.
	oversizeYAML := "model: " + strings.Repeat("a", proxyprofile.MaxClientProviderYAMLBytes+1)
	if overRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"yaml": oversizeYAML}, cookie, csrf); overRec.Code != http.StatusBadRequest {
		t.Fatalf("oversize yaml = %d, want 400", overRec.Code)
	}
	oversizeModels := make([]proxyprofile.ClientModelEntry, 0, 128)
	for i := range 128 {
		oversizeModels = append(oversizeModels, proxyprofile.ClientModelEntry{
			ID:    strings.Repeat("m", 520) + string(rune('a'+(i%26))),
			Alias: strings.Repeat("x", 60),
		})
	}
	if overCfgRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{
		"config": proxyprofile.ClientProviderConfig{Models: oversizeModels},
	}, cookie, csrf); overCfgRec.Code != http.StatusBadRequest {
		t.Fatalf("oversize marshalled config yaml = %d, want 400: %s", overCfgRec.Code, overCfgRec.Body.String())
	}
	paddedJSON := `{"config":{` + strings.Repeat(" ", proxyprofile.MaxClientProviderYAMLBytes+2048) + `"model":"small-model"}}`
	if padRec := rawAdminRequest(s, http.MethodPost, "provider-config/validate", paddedJSON, cookie, csrf); padRec.Code != http.StatusOK {
		t.Fatalf("JSON whitespace overhead should not trigger 64 KiB YAML cap: %d %s", padRec.Code, padRec.Body.String())
	}

	// 9. Wrong method rejected.
	webtest.Status(t, adminRequest(s, http.MethodGet, "provider-config/validate", nil, cookie, csrf), http.StatusNotFound, "GET validate")

	// 10. Read-only file mode still allows stateless validation.
	s.opts.ConfigFile = "operator-managed"
	if roRec := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"yaml": fixture}, cookie, csrf); roRec.Code != http.StatusOK {
		t.Fatalf("file-mode validate = %d: %s", roRec.Code, roRec.Body.String())
	}
	s.opts.ConfigFile = ""

	// 11. Revision never changed across any validate call.
	if s.snap.revision != startRev {
		t.Fatalf("validate mutated revision: got %d, want %d", s.snap.revision, startRev)
	}
}

func TestProviderConfigAdminSecurityAndAuth(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	configure(t, s, Config{Routes: []Route{
		{Name: "cdck", LocalPrefix: "/cdck/", Upstream: "https://cdck.example.test/v1", Enabled: true},
	}}, nil)
	callerToken := caller(t, s, "cdck")
	scopedAdminKey := issueAdminKey(t, s, cookie, csrf, "scoped-provisioner")
	operatorToken := strings.Repeat("a", 64)

	runReq := func(r *http.Request) *httptest.ResponseRecorder {
		rr := webtest.Serve(s.ServeHTTP, r)
		return rr
	}

	// Unauthenticated requests fail with 401.
	for _, tc := range []struct {
		method, path string
	}{
		{http.MethodGet, "provider-config/schema"},
		{http.MethodPost, "provider-config/validate"},
	} {
		req := httptest.NewRequest(tc.method, "http://localhost/_proxy/api/"+tc.path, strings.NewReader(`{"config":{}}`))
		req.Header.Set("Origin", "http://localhost")
		req.Header.Set("Content-Type", "application/json")
		if rr := runReq(req); rr.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated %s %s = %d, want 401", tc.method, tc.path, rr.Code)
		}

		// Caller token is rejected on admin endpoints.
		reqCaller := httptest.NewRequest(tc.method, "http://localhost/_proxy/api/"+tc.path, strings.NewReader(`{"config":{}}`))
		reqCaller.Header.Set("Origin", "http://localhost")
		reqCaller.Header.Set("Content-Type", "application/json")
		reqCaller.Header.Set("Authorization", "Bearer "+callerToken)
		if rr := runReq(reqCaller); rr.Code != http.StatusUnauthorized {
			t.Fatalf("caller token %s %s = %d, want 401", tc.method, tc.path, rr.Code)
		}

		// Scoped admin key (ak_...) is rejected on session-gated admin endpoints.
		reqScoped := webtest.JSON(tc.method, "http://localhost/_proxy/api/"+tc.path, `{"config":{}}`)
		reqScoped.Header.Set("Authorization", "Bearer "+scopedAdminKey.Token)
		if rr := runReq(reqScoped); rr.Code != http.StatusUnauthorized {
			t.Fatalf("scoped admin key %s %s = %d, want 401", tc.method, tc.path, rr.Code)
		}

		// Wrong Origin rejected with 403.
		reqOrigin := httptest.NewRequest(tc.method, "http://localhost/_proxy/api/"+tc.path, strings.NewReader(`{"config":{}}`))
		reqOrigin.Header.Set("Origin", "https://evil.example.test")
		reqOrigin.Header.Set("Content-Type", "application/json")
		reqOrigin.Header.Set("X-CSRF-Token", csrf)
		reqOrigin.AddCookie(cookie)
		if rr := runReq(reqOrigin); rr.Code != http.StatusForbidden {
			t.Fatalf("wrong origin %s %s = %d, want 403", tc.method, tc.path, rr.Code)
		}

		// Disallowed Host rejected with 403.
		reqHost := webtest.JSON(tc.method, "http://evil.example.test/_proxy/api/"+tc.path, `{"config":{}}`)
		reqHost.AddCookie(cookie)
		if rr := runReq(reqHost); rr.Code != http.StatusForbidden {
			t.Fatalf("bad host %s %s = %d, want 403", tc.method, tc.path, rr.Code)
		}
	}

	// Missing Origin on cookie-authenticated POST validate -> 403.
	reqNoOrigin := webtest.JSON(http.MethodPost, "http://localhost/_proxy/api/provider-config/validate", `{"config":{}}`)
	reqNoOrigin.Header.Set("X-CSRF-Token", csrf)
	reqNoOrigin.AddCookie(cookie)
	webtest.Status(t, runReq(reqNoOrigin), http.StatusForbidden, "missing origin validate")

	// Missing and wrong CSRF on cookie-authenticated POST validate -> 403.
	for _, badCSRF := range []string{"", "wrong-csrf"} {
		if rr := adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{"config": map[string]any{}}, cookie, badCSRF); rr.Code != http.StatusForbidden {
			t.Fatalf("csrf=%q validate = %d, want 403", badCSRF, rr.Code)
		}
	}

	// Non-browser operator bearer token works on GET schema and POST validate without Origin/CSRF.
	reqSchemaBearer := httptest.NewRequest(http.MethodGet, "http://localhost/_proxy/api/provider-config/schema", nil)
	reqSchemaBearer.Header.Set("Authorization", "Bearer "+operatorToken)
	webtest.Status(t, runReq(reqSchemaBearer), http.StatusOK, "operator bearer GET schema")
	reqValBearer := httptest.NewRequest(http.MethodPost, "http://localhost/_proxy/api/provider-config/validate", strings.NewReader(`{"config":{}}`))
	reqValBearer.Header.Set("Authorization", "Bearer "+operatorToken)
	reqValBearer.Header.Set("Content-Type", "application/json")
	webtest.Status(t, runReq(reqValBearer), http.StatusOK, "operator bearer POST validate")
}

func TestProviderConfigSaveCanonicalRelayAndReadOnly(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	fixture := loadCDCKMoMFixture(t)

	configure(t, s, Config{
		Providers: map[string]Provider{
			"cdck_mom": {Label: "CDCK MoM"},
			"relay_db": {Label: "Relay DB", Family: relayFamily},
		},
		Routes: []Route{
			{Name: "cdck_mom", Provider: "cdck_mom", LocalPrefix: "/cdck_mom/", Upstream: "https://cdck.example.test/v1", Enabled: true},
			{Name: "relay_db", Provider: "relay_db", LocalPrefix: "/relay_db/", Upstream: "https://relay.example.test/api", Enabled: true, Allow: []string{"GET =/query"}},
		},
	}, nil)

	// Validate JSON config -> save returned canonical config_yaml through existing revisioned PUT.
	parsedFixture, err := proxyprofile.ParseClientProviderYAML([]byte(fixture))
	must.NoErr(t, err, "parse fixture")
	val := proxyResponse[providerplan.ClientConfigValidation](t, adminRequest(s, http.MethodPost, "provider-config/validate", map[string]any{
		"config": parsedFixture,
	}, cookie, csrf), http.StatusOK)
	if val.ConfigYAML != fixture {
		t.Fatalf("canonical YAML mismatch:\ngot:\n%s\nwant:\n%s", val.ConfigYAML, fixture)
	}

	revBefore := s.snap.revision
	saved := proxyResponse[struct {
		Revision   int64                              `json:"revision"`
		Config     *proxyprofile.ClientProviderConfig `json:"config"`
		ConfigYAML string                             `json:"config_yaml"`
	}](t, adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": revBefore,
		"provider": "cdck_mom",
		"yaml":     val.ConfigYAML,
	}, cookie, csrf), http.StatusOK)
	if saved.Revision <= revBefore {
		t.Fatalf("revision did not advance: before=%d after=%d", revBefore, saved.Revision)
	}
	if saved.ConfigYAML != fixture || saved.Config == nil || saved.Config.Type != providerspec.TypeVLLM {
		t.Fatalf("saved provider config mismatch: %+v", saved)
	}

	// Stale revision on PUT returns 409.
	if stale := adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": revBefore,
		"provider": "cdck_mom",
		"yaml":     val.ConfigYAML,
	}, cookie, csrf); stale.Code != http.StatusConflict {
		t.Fatalf("stale revision PUT = %d, want 409", stale.Code)
	}

	// Relay provider rejects client config.
	if relayRec := adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "relay_db",
		"yaml":     "model: anything\n",
	}, cookie, csrf); relayRec.Code != http.StatusBadRequest {
		t.Fatalf("relay PUT = %d, want 400: %s", relayRec.Code, relayRec.Body.String())
	}

	// Read-only (file) mode refuses PUT with 409 as today.
	s.opts.ConfigFile = "operator-managed"
	if roPut := adminRequest(s, http.MethodPut, "provider-config", map[string]any{
		"revision": s.snap.revision,
		"provider": "cdck_mom",
		"yaml":     "",
	}, cookie, csrf); roPut.Code != http.StatusConflict {
		t.Fatalf("file-mode PUT = %d, want 409: %s", roPut.Code, roPut.Body.String())
	}
}
