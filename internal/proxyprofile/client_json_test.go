package proxyprofile

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func boolPtr(v bool) *bool          { return &v }
func intPtr(v int) *int             { return &v }
func float64Ptr(v float64) *float64 { return &v }

func TestCDCKMoMFixtureRoundTripAndProjections(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "cdck_mom.yml"))
	must.NoErr(t, err)
	wantYAML := strings.TrimRight(string(raw), "\n")

	cfg, err := ParseClientProviderYAML(raw)
	must.NoErr(t, err, "ParseClientProviderYAML failed")
	gotYAML, err := MarshalClientProviderYAML(cfg)
	must.NoErr(t, err, "MarshalClientProviderYAML failed")
	if gotYAML != wantYAML {
		t.Fatalf("canonical YAML mismatch:\ngot:\n%s\nwant:\n%s", gotYAML, wantYAML)
	}

	// JSON -> ParseClientProviderJSON -> MarshalClientProviderYAML produces identical YAML.
	jsonBytes, err := json.Marshal(cfg)
	must.NoErr(t, err)
	fromJSON, err := ParseClientProviderJSON(jsonBytes)
	must.NoErr(t, err, "ParseClientProviderJSON failed")
	fromJSONYAML, err := MarshalClientProviderYAML(fromJSON)
	must.NoErr(t, err)
	if fromJSONYAML != wantYAML {
		t.Fatalf("JSON round-trip YAML mismatch:\ngot:\n%s\nwant:\n%s", fromJSONYAML, wantYAML)
	}

	// Baseline advertised projection drops headers.
	baseAdvertised := cfg.Advertised()
	if baseAdvertised == nil || len(baseAdvertised.Headers) != 0 {
		t.Fatalf("expected non-nil advertised config without headers, got %+v", baseAdvertised)
	}
	baseAdvJSON, err := json.Marshal(baseAdvertised)
	must.NoErr(t, err)
	if strings.Contains(string(baseAdvJSON), "headers") || strings.Contains(string(baseAdvJSON), "X-Discourse-AI-Site") {
		t.Fatalf("advertised JSON leaked headers: %s", baseAdvJSON)
	}

	// Add provider Shadow and model On (threshold 0.35) stall guard blocks.
	withGuard := cfg
	withGuard.Models = append([]ClientModelEntry(nil), cfg.Models...)
	withGuard.StallGuard = &ClientStallGuard{Enabled: boolPtr(true), Shadow: boolPtr(true)}
	withGuard.Models[0].StallGuard = &ClientStallGuard{Enabled: boolPtr(true), Shadow: boolPtr(false), Threshold: float64Ptr(0.35)}
	must.NoErr(t, withGuard.Validate(), "withGuard.Validate() failed")

	// Alternate legacy and capable projections against the same snapshot.
	caps := map[string]bool{StallGuardDiscoveryCapability: true}
	legacy1 := withGuard.AdvertisedFor(nil)
	capable1 := withGuard.AdvertisedFor(caps)
	legacy2 := withGuard.AdvertisedFor(map[string]bool{})

	legacyJSON1, err := json.Marshal(legacy1)
	must.NoErr(t, err)
	legacyJSON2, err := json.Marshal(legacy2)
	must.NoErr(t, err)
	if !bytes.Equal(legacyJSON1, baseAdvJSON) || !bytes.Equal(legacyJSON2, baseAdvJSON) {
		t.Fatalf("legacy projection changed after adding stall_guard:\ngot1: %s\ngot2: %s\nwant: %s", legacyJSON1, legacyJSON2, baseAdvJSON)
	}
	if strings.Contains(string(legacyJSON1), "stall_guard") {
		t.Fatalf("legacy projection leaked stall_guard: %s", legacyJSON1)
	}

	// Legacy payload must decode with strict decoder.
	must.NoErr(t, must.ErrOf(ParseClientProviderJSON(legacyJSON1)), "legacy projection failed strict JSON decode")

	// Capable projection includes both stall_guard blocks and still omits headers.
	if capable1 == nil || capable1.StallGuard == nil || capable1.Models[0].StallGuard == nil {
		t.Fatalf("capable projection missing stall_guard: %+v", capable1)
	}
	if len(capable1.Headers) != 0 {
		t.Fatalf("capable projection leaked headers: %+v", capable1.Headers)
	}
	if !*capable1.StallGuard.Enabled || !*capable1.StallGuard.Shadow {
		t.Fatalf("unexpected provider stall_guard: %+v", capable1.StallGuard)
	}
	if !*capable1.Models[0].StallGuard.Enabled || *capable1.Models[0].StallGuard.Shadow || *capable1.Models[0].StallGuard.Threshold != 0.35 {
		t.Fatalf("unexpected model stall_guard: %+v", capable1.Models[0].StallGuard)
	}

	// Original snapshot was never mutated.
	if len(withGuard.Headers) != 1 || withGuard.StallGuard == nil || withGuard.Models[0].StallGuard == nil {
		t.Fatalf("AdvertisedFor mutated original config: %+v", withGuard)
	}
}

func TestAdvertisedForNilAndEdgeProjections(t *testing.T) {
	var nilCfg *ClientProviderConfig
	if got := nilCfg.AdvertisedFor(nil); got != nil {
		t.Fatalf("nil.AdvertisedFor(nil) = %+v, want nil", got)
	}
	if got := nilCfg.AdvertisedFor(map[string]bool{StallGuardDiscoveryCapability: true}); got != nil {
		t.Fatalf("nil.AdvertisedFor(caps) = %+v, want nil", got)
	}
	if got := nilCfg.Advertised(); got != nil {
		t.Fatalf("nil.Advertised() = %+v, want nil", got)
	}

	// Config with only stall_guard becomes nil without capability, preserved with capability.
	guardOnly := &ClientProviderConfig{
		StallGuard: &ClientStallGuard{Enabled: boolPtr(true)},
	}
	if got := guardOnly.AdvertisedFor(nil); got != nil {
		t.Fatalf("guard-only without cap = %+v, want nil", got)
	}
	if got := guardOnly.AdvertisedFor(map[string]bool{StallGuardDiscoveryCapability: true}); got == nil || got.StallGuard == nil || !*got.StallGuard.Enabled {
		t.Fatalf("guard-only with cap = %+v", got)
	}

	// Model with only ID + stall_guard reverts to plain string when stripped.
	idAndGuard := &ClientProviderConfig{
		Type: providerspec.TypeVLLM,
		Models: []ClientModelEntry{
			{ID: "plain-model", StallGuard: &ClientStallGuard{Enabled: boolPtr(true)}},
		},
	}
	legacy := idAndGuard.AdvertisedFor(nil)
	if legacy == nil || len(legacy.Models) != 1 || !legacy.Models[0].IsSimple() {
		t.Fatalf("expected simple model after stripping stall_guard, got %+v", legacy)
	}
	legacyJSON, err := json.Marshal(legacy)
	must.NoErr(t, err)
	if !strings.Contains(string(legacyJSON), `"models":["plain-model"]`) {
		t.Fatalf("model did not marshal as string after stripping stall_guard: %s", legacyJSON)
	}
	// Original model still keeps its stall_guard.
	if idAndGuard.Models[0].StallGuard == nil || idAndGuard.Models[0].IsSimple() {
		t.Fatalf("AdvertisedFor mutated original model entry: %+v", idAndGuard.Models[0])
	}
	// Capable client receives object with stall_guard.
	capable := idAndGuard.AdvertisedFor(map[string]bool{StallGuardDiscoveryCapability: true})
	if capable == nil || capable.Models[0].IsSimple() || capable.Models[0].StallGuard == nil {
		t.Fatalf("capable projection lost model stall_guard: %+v", capable)
	}
}

func TestClientStallGuardZeroFalseAndEmptyBlocks(t *testing.T) {
	// Empty stall_guard blocks are zero and dropped on marshal.
	empty := ClientProviderConfig{
		StallGuard: &ClientStallGuard{},
	}
	if !empty.IsZero() {
		t.Fatal("config with only empty sub-blocks should be IsZero()")
	}
	if y, err := MarshalClientProviderYAML(empty); err != nil || y != "" {
		t.Fatalf("MarshalClientProviderYAML(empty) = %q, %v; want empty", y, err)
	}

	withEmptyGuard := ClientProviderConfig{
		Type:       providerspec.TypeVLLM,
		StallGuard: &ClientStallGuard{},
		Models: []ClientModelEntry{
			{ID: "m1", StallGuard: &ClientStallGuard{}},
			{ID: "m2", Alias: "a2", StallGuard: &ClientStallGuard{}},
		},
	}
	if !withEmptyGuard.Models[0].IsSimple() {
		t.Fatal("model with only ID and empty StallGuard should be IsSimple()")
	}
	yamlOut, err := MarshalClientProviderYAML(withEmptyGuard)
	must.NoErr(t, err)
	if strings.Contains(yamlOut, "stall_guard") {
		t.Fatalf("empty stall_guard leaked into YAML:\n%s", yamlOut)
	}
	jsonOut, err := json.Marshal(withEmptyGuard)
	must.NoErr(t, err)
	if strings.Contains(string(jsonOut), "stall_guard") {
		t.Fatalf("empty stall_guard leaked into JSON: %s", jsonOut)
	}

	// Explicit false and 0 values must survive YAML and JSON round-trips.
	explicitZero := ClientProviderConfig{
		Type: providerspec.TypeVLLM,
		StallGuard: &ClientStallGuard{
			Enabled:   boolPtr(false),
			Shadow:    boolPtr(false),
			Threshold: float64Ptr(0),
			MaxNudges: intPtr(1),
		},
		Models: []ClientModelEntry{
			{
				ID: "m1",
				StallGuard: &ClientStallGuard{
					Enabled:   boolPtr(false),
					Threshold: float64Ptr(0),
				},
			},
		},
	}
	if explicitZero.StallGuard.IsZero() || explicitZero.Models[0].IsSimple() {
		t.Fatal("explicit false/0 stall_guard must not be considered zero/simple")
	}
	y, err := MarshalClientProviderYAML(explicitZero)
	must.NoErr(t, err)
	reparsedYAML, err := ParseClientProviderYAML([]byte(y))
	if err != nil {
		t.Fatalf("reparsing explicit false/0 YAML failed: %v\n%s", err, y)
	}
	if !reflect.DeepEqual(reparsedYAML, explicitZero) {
		t.Fatalf("YAML round-trip lost false/0 values:\ngot:  %+v\nwant: %+v", reparsedYAML, explicitZero)
	}
	j, err := json.Marshal(explicitZero)
	must.NoErr(t, err)
	reparsedJSON, err := ParseClientProviderJSON(j)
	if err != nil {
		t.Fatalf("reparsing explicit false/0 JSON failed: %v\n%s", err, j)
	}
	if !reflect.DeepEqual(reparsedJSON, explicitZero) {
		t.Fatalf("JSON round-trip lost false/0 values:\ngot:  %+v\nwant: %+v", reparsedJSON, explicitZero)
	}
}

func TestClientStallGuardValidationAndNonFiniteYAML(t *testing.T) {
	cases := []struct {
		name     string
		cfg      ClientProviderConfig
		wantPath string
	}{
		{
			name:     "provider threshold below 0",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{Threshold: float64Ptr(-0.01)}},
			wantPath: "stall_guard.threshold",
		},
		{
			name:     "provider threshold above 1",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{Threshold: float64Ptr(1.01)}},
			wantPath: "stall_guard.threshold",
		},
		{
			name:     "provider threshold NaN",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{Threshold: float64Ptr(math.NaN())}},
			wantPath: "stall_guard.threshold",
		},
		{
			name:     "provider threshold Inf",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{Threshold: float64Ptr(math.Inf(1))}},
			wantPath: "stall_guard.threshold",
		},
		{
			name:     "provider max_nudges below 1",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{MaxNudges: intPtr(0)}},
			wantPath: "stall_guard.max_nudges",
		},
		{
			name:     "provider max_nudges above 3",
			cfg:      ClientProviderConfig{StallGuard: &ClientStallGuard{MaxNudges: intPtr(4)}},
			wantPath: "stall_guard.max_nudges",
		},
		{
			name: "model threshold out of range",
			cfg: ClientProviderConfig{
				Models: []ClientModelEntry{{ID: "m", StallGuard: &ClientStallGuard{Threshold: float64Ptr(1.5)}}},
			},
			wantPath: "models[0].stall_guard.threshold",
		},
		{
			name: "model max_nudges out of range",
			cfg: ClientProviderConfig{
				Models: []ClientModelEntry{{ID: "m", StallGuard: &ClientStallGuard{MaxNudges: intPtr(4)}}},
			},
			wantPath: "models[0].stall_guard.max_nudges",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.Validate()
			if err == nil {
				t.Fatal("expected validation error")
			}
			assertFieldErrorPath(t, err, tc.wantPath)
		})
	}

	for _, raw := range []string{
		"stall_guard:\n  threshold: .nan\n",
		"stall_guard:\n  threshold: .inf\n",
		"stall_guard:\n  threshold: -.inf\n",
	} {
		if _, err := ParseClientProviderYAML([]byte(raw)); err == nil {
			t.Errorf("accepted non-finite YAML threshold: %s", raw)
		}
	}
}

func TestImportTermLLMProviderYAMLStallGuardBareAndWrapped(t *testing.T) {
	// Bare block containing ONLY stall_guard must not be unwrapped as provider name "stall_guard".
	bare := "stall_guard:\n  enabled: true\n  shadow: true\n"
	parsedBare, err := ImportTermLLMProviderYAML([]byte(bare))
	must.NoErr(t, err, "bare stall_guard import failed")
	if parsedBare.Name != "" {
		t.Fatalf("bare stall_guard misread as provider name %q", parsedBare.Name)
	}
	if parsedBare.Config.StallGuard == nil || parsedBare.Config.StallGuard.Enabled == nil || !*parsedBare.Config.StallGuard.Enabled || parsedBare.Config.StallGuard.Shadow == nil || !*parsedBare.Config.StallGuard.Shadow {
		t.Fatalf("bare stall_guard lost values: %+v", parsedBare.Config.StallGuard)
	}

	// Wrapped form keeps provider name and stall_guard on provider and model while stripping secrets.
	wrapped := `
cdck_mom:
  type: vllm
  api_key: super-secret
  base_url: https://vllm.example.test/v1
  stall_guard:
    enabled: true
    threshold: 0.25
  models:
    - id: CDCK/MoM
      stall_guard:
        enabled: false
`
	parsedWrapped, err := ImportTermLLMProviderYAML([]byte(wrapped))
	must.NoErr(t, err, "wrapped stall_guard import failed")
	if parsedWrapped.Name != "cdck_mom" {
		t.Fatalf("Name = %q, want cdck_mom", parsedWrapped.Name)
	}
	if got := strings.Join(parsedWrapped.Stripped, ","); got != "api_key,base_url" {
		t.Fatalf("Stripped = %q, want api_key,base_url", got)
	}
	if parsedWrapped.Config.StallGuard == nil || !*parsedWrapped.Config.StallGuard.Enabled || *parsedWrapped.Config.StallGuard.Threshold != 0.25 {
		t.Fatalf("provider stall_guard = %+v", parsedWrapped.Config.StallGuard)
	}
	if len(parsedWrapped.Config.Models) != 1 || parsedWrapped.Config.Models[0].StallGuard == nil || *parsedWrapped.Config.Models[0].StallGuard.Enabled {
		t.Fatalf("model stall_guard = %+v", parsedWrapped.Config.Models)
	}

	// providers: wrapper form.
	doubleWrapped := "providers:\n" + indentLines(wrapped, "  ")
	parsedDouble, err := ImportTermLLMProviderYAML([]byte(doubleWrapped))
	must.NoErr(t, err, "providers-wrapped stall_guard import failed")
	if parsedDouble.Name != "cdck_mom" || parsedDouble.Config.StallGuard == nil || !*parsedDouble.Config.StallGuard.Enabled {
		t.Fatalf("double-wrapped parse = %+v", parsedDouble)
	}
}

func indentLines(s, prefix string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			b.WriteString(prefix + line + "\n")
		}
	}
	return b.String()
}

func TestParseClientProviderJSONStrictness(t *testing.T) {
	// Empty mapping {} is valid and distinct from missing/null.
	empty, err := ParseClientProviderJSON([]byte(`{}`))
	must.NoErr(t, err, "ParseClientProviderJSON({}) failed")
	if !empty.IsZero() {
		t.Fatalf("ParseClientProviderJSON({}) was not zero: %+v", empty)
	}

	// Valid nested enabled keys are accepted while top-level enabled is rejected.
	nested, err := ParseClientProviderJSON([]byte(`{
		"type": "vllm",
		"responses": {"multi_agent": {"enabled": true}},
		"stall_guard": {"enabled": true, "shadow": false, "threshold": 0.2, "max_nudges": 2},
		"models": ["plain-id", {"id": "fancy", "stall_guard": {"enabled": false}}]
	}`))
	must.NoErr(t, err, "valid nested JSON failed")
	if nested.Responses == nil || nested.Responses.MultiAgent == nil || !nested.Responses.MultiAgent.Enabled {
		t.Fatalf("nested responses lost: %+v", nested.Responses)
	}
	if nested.StallGuard == nil || !*nested.StallGuard.Enabled || *nested.StallGuard.MaxNudges != 2 {
		t.Fatalf("nested stall_guard lost: %+v", nested.StallGuard)
	}

	rejectCases := []struct {
		name         string
		raw          string
		wantSubstr   string
		wantNoPath   bool
		wantPath     string
		forbidSubstr string
	}{
		{"empty input", "", "must be an object", true, "", ""},
		{"whitespace input", "   \n ", "must be an object", true, "", ""},
		{"null input", "null", "must be an object", true, "", ""},
		{"array input", "[]", "must be an object", true, "", ""},
		{"string input", `"vllm"`, "must be an object", true, "", ""},
		{"trailing object", `{"type":"vllm"}{"type":"openai"}`, "trailing data", true, "", ""},
		{"trailing number", `{"type":"vllm"} 123`, "trailing data", true, "", ""},
		{"duplicate top-level key", `{"type":"vllm","type":"openai"}`, "duplicate JSON key", true, "", ""},
		{"duplicate nested key", `{"stall_guard":{"enabled":true,"enabled":false}}`, "duplicate JSON key", true, "", ""},
		{"duplicate model key", `{"models":[{"id":"a","id":"b"}]}`, "duplicate JSON key", true, "", ""},
		{"duplicate header key", `{"headers":{"X-Site":"a","X-Site":"b"}}`, "duplicate JSON key", true, "", ""},
		{"duplicate header case-insensitive", `{"headers":{"X-Site":"a","x-site":"b"}}`, "more than once", false, "headers", ""},
		{"case-folded top key", `{"Type":"vllm"}`, "unknown field", true, "", ""},
		{"case-folded model key", `{"models":[{"ID":"m"}]}`, "unknown field", true, "", ""},
		{"case-folded stall_guard key", `{"stall_guard":{"Enabled":true}}`, "unknown field", true, "", ""},
		{"unknown top key", `{"unknown_field": 123}`, "unknown field", true, "", ""},
		{"unknown nested key", `{"responses":{"bogus":"x"}}`, "unknown field", true, "", ""},
		{"unknown model key", `{"models":[{"id":"m","bogus":1}]}`, "unknown field", true, "", ""},
		{"forbidden api_key", `{"api_key":"super-secret-token"}`, "not allowed", false, "api_key", "super-secret-token"},
		{"forbidden base_url", `{"base_url":"https://evil.example"}`, "not allowed", false, "base_url", "evil.example"},
		{"forbidden enabled", `{"enabled":true}`, "not allowed", false, "enabled", ""},
		{"forbidden env", `{"env":{"FOO":"bar"}}`, "not allowed", false, "env", "bar"},
		{"forbidden proxy", `{"proxy":{"url":"https://x.invalid"}}`, "not allowed", false, "proxy", "x.invalid"},
		{"null model entry", `{"models":[null]}`, "string or object", true, "", ""},
		{"numeric model entry", `{"models":[123]}`, "string or object", true, "", ""},
		{"float into int", `{"context_window": 1.5}`, "invalid provider config JSON", true, "", ""},
		{"secret string into int not echoed", `{"context_window": "secret-leak-value"}`, "invalid provider config JSON", true, "", "secret-leak-value"},
		{"validation path min_p", `{"min_p": 1.5}`, "min_p", false, "min_p", ""},
		{"validation path model effort", `{"models":[{"id":"m","reasoning_efforts":["low"],"default_reasoning_effort":"high"}]}`, "not listed in reasoning_efforts", false, "models[0].default_reasoning_effort", ""},
	}
	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseClientProviderJSON([]byte(tc.raw))
			if err == nil {
				t.Fatalf("expected error for %s", tc.raw)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("error = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			if tc.forbidSubstr != "" && strings.Contains(err.Error(), tc.forbidSubstr) {
				t.Fatalf("error echoed forbidden raw value %q: %q", tc.forbidSubstr, err.Error())
			}
			var fe *FieldError
			hasFE := errors.As(err, &fe)
			if tc.wantNoPath && hasFE {
				t.Fatalf("expected no FieldError path, got FieldError{Path:%q, Message:%q}", fe.Path, fe.Message)
			}
			if tc.wantPath != "" {
				assertFieldErrorPath(t, err, tc.wantPath)
			}
		})
	}
}

func TestParseClientProviderJSON64KiBCapOnCanonicalYAML(t *testing.T) {
	// Padded JSON larger than 64 KiB whose canonical YAML is tiny must succeed.
	padded := `{"type":` + strings.Repeat(" ", MaxClientProviderYAMLBytes+1024) + `"vllm"}`
	cfg, err := ParseClientProviderJSON([]byte(padded))
	must.NoErr(t, err, "padded JSON with tiny YAML was rejected")
	if cfg.Type != providerspec.TypeVLLM {
		t.Fatalf("Type = %q, want vllm", cfg.Type)
	}

	// Valid JSON whose canonical YAML exceeds 64 KiB must fail.
	var models []string
	for i := range 100 {
		models = append(models, fmt.Sprintf("%q", fmt.Sprintf("m%03d-%s", i, strings.Repeat("x", 700))))
	}
	hugeYAML := `{"type":"vllm","models":[` + strings.Join(models, ",") + `]}`
	if _, err := ParseClientProviderJSON([]byte(hugeYAML)); err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Fatalf("expected 64 KiB cap error, got %v", err)
	}
}

// The absence of a block is not the same as an explicit empty block: discovery
// checks the pointer before applying the override. Editing the guard must not
// silently change existing upload or Responses configuration.
func TestGuardEditPreservesExistingNestedBlocks(t *testing.T) {
	cfg, err := ParseClientProviderJSON([]byte(`{"responses":{"multi_agent":{"enabled":false}},"file_upload":{},"stall_guard":{"threshold":0}}`))
	must.NoErr(t, err)
	y, err := MarshalClientProviderYAML(cfg)
	must.NoErr(t, err)
	round, err := ParseClientProviderYAML([]byte(y))
	must.NoErr(t, err)
	if round.FileUpload == nil || round.Responses == nil || round.Responses.MultiAgent == nil || round.Responses.MultiAgent.Enabled {
		t.Fatalf("lost nested overrides: %s", y)
	}
}
