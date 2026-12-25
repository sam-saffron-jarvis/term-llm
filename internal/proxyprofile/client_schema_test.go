package proxyprofile

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/providerspec"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func collectStructLeafPaths(t reflect.Type, scope, prefix string, out map[schemaFieldKey]reflect.Type) {
	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name := jsonTagName(f)
		if name == "" {
			continue
		}
		if scope == ClientConfigScopeProvider && prefix == "" && name == "models" {
			continue
		}
		path := joinSchemaPath(prefix, name)
		ft := f.Type
		elem := ft
		if elem.Kind() == reflect.Pointer {
			elem = elem.Elem()
		}
		if elem.Kind() == reflect.Struct {
			collectStructLeafPaths(elem, scope, path, out)
			continue
		}
		out[schemaFieldKey{scope: scope, path: path}] = ft
	}
}

func TestClientConfigSchemaParityBothWays(t *testing.T) {
	reflected := make(map[schemaFieldKey]reflect.Type)
	collectStructLeafPaths(reflect.TypeFor[ClientProviderConfig](), ClientConfigScopeProvider, "", reflected)
	collectStructLeafPaths(reflect.TypeFor[ClientModelEntry](), ClientConfigScopeModel, "", reflected)

	schema := ClientConfigSchema()
	seenCatalog := make(map[schemaFieldKey]ClientConfigFieldSchema, len(schema.Fields))
	for _, field := range schema.Fields {
		if field.Scope == ClientConfigScopeProvider && field.Path == "models" {
			t.Fatal("catalog must not contain a provider-level models row")
		}
		if field.Category == "" {
			t.Errorf("field %s.%s has empty category", field.Scope, field.Path)
		}
		key := schemaFieldKey{scope: field.Scope, path: field.Path}
		if _, dup := seenCatalog[key]; dup {
			t.Errorf("duplicate catalog entry for %s.%s", field.Scope, field.Path)
		}
		seenCatalog[key] = field
		ft, ok := reflected[key]
		if !ok {
			t.Errorf("catalog entry %s.%s has no matching Go struct leaf", field.Scope, field.Path)
			continue
		}
		wantTristate := ft.Kind() == reflect.Pointer && ft.Elem().Kind() == reflect.Bool
		if field.Tristate != wantTristate {
			t.Errorf("field %s.%s tristate = %t, want %t (Go type %s)", field.Scope, field.Path, field.Tristate, wantTristate, ft)
		}
	}

	for key := range reflected {
		if _, ok := seenCatalog[key]; !ok {
			t.Errorf("Go struct leaf %s.%s is missing from ClientConfigSchema()", key.scope, key.path)
		}
	}
	for key := range clientSchemaMetadata {
		if _, ok := reflected[key]; !ok {
			t.Errorf("clientSchemaMetadata entry %s.%s has no matching Go struct leaf", key.scope, key.path)
		}
	}
}

func TestClientModelEntryMatchesObjectTwin(t *testing.T) {
	a := reflect.TypeFor[ClientModelEntry]()
	b := reflect.TypeFor[clientModelEntryObject]()
	if a.NumField() != b.NumField() {
		t.Fatalf("ClientModelEntry has %d fields, clientModelEntryObject has %d", a.NumField(), b.NumField())
	}
	for i := range a.NumField() {
		fa, fb := a.Field(i), b.Field(i)
		if fa.Name != fb.Name || fa.Type != fb.Type || fa.Tag != fb.Tag {
			t.Errorf("field %d mismatch: %v vs %v", i, fa, fb)
		}
	}
}

func TestClientConfigSchemaKindsPrimaryAndMetadata(t *testing.T) {
	schema := ClientConfigSchema()

	if schema.Limits != (ClientConfigSchemaLimits{Models: 256, ReasoningEfforts: 32, Headers: 32}) {
		t.Fatalf("unexpected limits: %+v", schema.Limits)
	}
	wantEfforts := []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
	if !slices.Equal(schema.EffortSuggestions, wantEfforts) {
		t.Fatalf("effort_suggestions = %v, want %v", schema.EffortSuggestions, wantEfforts)
	}

	// Verify every required kind is present in the catalog.
	kinds := map[string]int{}
	byKey := map[schemaFieldKey]ClientConfigFieldSchema{}
	for _, f := range schema.Fields {
		kinds[f.Kind]++
		byKey[schemaFieldKey{scope: f.Scope, path: f.Path}] = f
	}
	for _, wantKind := range []string{"string", "enum", "bool", "int", "number", "string_list", "string_map"} {
		if kinds[wantKind] == 0 {
			t.Errorf("kind %q not represented in schema catalog", wantKind)
		}
	}

	// Verify primary flags exactly match the contract.
	wantProviderPrimary := map[string]bool{
		"type":                   true,
		"model":                  true,
		"context_window":         true,
		"max_output_tokens":      true,
		"headers":                true,
		"stall_guard.enabled":    true,
		"stall_guard.shadow":     true,
		"stall_guard.threshold":  true,
		"stall_guard.max_nudges": true,
	}
	wantModelPrimary := map[string]bool{
		"id":                       true,
		"alias":                    true,
		"reasoning_efforts":        true,
		"default_reasoning_effort": true,
		"stall_guard.enabled":      true,
		"stall_guard.shadow":       true,
		"stall_guard.threshold":    true,
		"stall_guard.max_nudges":   true,
	}
	for _, f := range schema.Fields {
		wantPrimary := wantProviderPrimary[f.Path]
		if f.Scope == ClientConfigScopeModel {
			wantPrimary = wantModelPrimary[f.Path]
		}
		if f.Primary != wantPrimary {
			t.Errorf("%s.%s primary = %t, want %t", f.Scope, f.Path, f.Primary, wantPrimary)
		}
		wantProxyOnly := f.Scope == ClientConfigScopeProvider && f.Path == "headers"
		if f.ProxyOnly != wantProxyOnly {
			t.Errorf("%s.%s proxy_only = %t, want %t", f.Scope, f.Path, f.ProxyOnly, wantProxyOnly)
		}
	}

	// Spot-check specific tristate vs plain bool vs pointer number derivations.
	if !byKey[schemaFieldKey{ClientConfigScopeModel, "parse_reasoning"}].Tristate {
		t.Error("model.parse_reasoning must be tristate")
	}
	if byKey[schemaFieldKey{ClientConfigScopeProvider, "responses.multi_agent.enabled"}].Tristate {
		t.Error("provider.responses.multi_agent.enabled must not be tristate")
	}
	if byKey[schemaFieldKey{ClientConfigScopeProvider, "min_p"}].Tristate {
		t.Error("provider.min_p must not be tristate")
	}
	if byKey[schemaFieldKey{ClientConfigScopeProvider, "vllm_thinking_param"}].Primary {
		t.Error("vllm_thinking_param must not be primary")
	}

	// Provider types must come from All() and match Validate() eligibility.
	if len(schema.ProviderTypes) == 0 {
		t.Fatal("provider_types is empty")
	}
	typeField := byKey[schemaFieldKey{ClientConfigScopeProvider, "type"}]
	if typeField.Kind != "enum" || !slices.Equal(typeField.Values, schema.ProviderTypes) {
		t.Fatalf("type field kind=%q values=%v, want enum matching provider_types=%v", typeField.Kind, typeField.Values, schema.ProviderTypes)
	}
	for _, pt := range schema.ProviderTypes {
		if err := (ClientProviderConfig{Type: providerspec.Type(pt)}).Validate(); err != nil {
			t.Errorf("advertised provider_type %q failed Validate(): %v", pt, err)
		}
	}
	if slices.Contains(schema.ProviderTypes, string(providerspec.TypeCursorBin)) {
		t.Error("gated provider cursor-bin must not appear in provider_types")
	}

	wantOwnLoop := []string{"claude-bin", "grok-bin", "agy-bin"}
	if !slices.Equal(schema.OwnLoopTypes, wantOwnLoop) {
		t.Fatalf("own_loop_types = %v, want %v", schema.OwnLoopTypes, wantOwnLoop)
	}
	for _, ol := range schema.OwnLoopTypes {
		if !slices.Contains(schema.ProviderTypes, ol) {
			t.Errorf("own_loop_type %q missing from provider_types", ol)
		}
	}

	// Verify JSON wire shape preserves min: 0 and exact top-level keys.
	raw, err := json.Marshal(schema)
	must.NoErr(t, err)
	var decoded map[string]any
	must.NoErr(t, json.Unmarshal(raw, &decoded))
	for _, key := range []string{"fields", "limits", "effort_suggestions", "provider_types", "own_loop_types"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("schema JSON missing top-level key %q", key)
		}
	}
	if !strings.Contains(string(raw), `"path":"min_p"`) || !strings.Contains(string(raw), `"min":0,"max":1`) {
		t.Errorf("schema JSON did not preserve zero min bound for min_p: %s", raw)
	}
}

func TestClientConfigSchemaBoundsMatchValidate(t *testing.T) {
	schema := ClientConfigSchema()
	for _, field := range schema.Fields {
		if field.Min == nil && field.Max == nil && field.Kind != "enum" {
			continue
		}
		t.Run(field.Scope+"."+field.Path, func(t *testing.T) {
			if field.Kind == "enum" {
				for _, v := range field.Values {
					cfg := configWithScalarValue(t, field.Scope, field.Path, v)
					if err := cfg.Validate(); err != nil {
						t.Errorf("enum value %q rejected: %v", v, err)
					}
				}
				bad := configWithScalarValue(t, field.Scope, field.Path, "not-a-valid-enum-value")
				err := bad.Validate()
				if err == nil {
					t.Fatalf("invalid enum value accepted for %s.%s", field.Scope, field.Path)
				}
				assertFieldErrorPath(t, err, expectedValidationPath(field.Scope, field.Path))
				return
			}
			if field.Min != nil {
				okCfg := configWithNumericValue(t, field.Scope, field.Path, field.Kind, *field.Min)
				if err := okCfg.Validate(); err != nil {
					t.Errorf("min value %v rejected: %v", *field.Min, err)
				}
				below := *field.Min - 1
				if field.Kind == "number" {
					below = *field.Min - 0.01
				}
				badCfg := configWithNumericValue(t, field.Scope, field.Path, field.Kind, below)
				err := badCfg.Validate()
				if err == nil {
					t.Fatalf("below-min value %v accepted for %s.%s", below, field.Scope, field.Path)
				}
				assertFieldErrorPath(t, err, expectedValidationPath(field.Scope, field.Path))
			}
			if field.Max != nil {
				okCfg := configWithNumericValue(t, field.Scope, field.Path, field.Kind, *field.Max)
				if err := okCfg.Validate(); err != nil {
					t.Errorf("max value %v rejected: %v", *field.Max, err)
				}
				above := *field.Max + 1
				if field.Kind == "number" {
					above = *field.Max + 0.01
				}
				badCfg := configWithNumericValue(t, field.Scope, field.Path, field.Kind, above)
				err := badCfg.Validate()
				if err == nil {
					t.Fatalf("above-max value %v accepted for %s.%s", above, field.Scope, field.Path)
				}
				assertFieldErrorPath(t, err, expectedValidationPath(field.Scope, field.Path))
			}
		})
	}
}

func expectedValidationPath(scope, path string) string {
	if scope == ClientConfigScopeModel {
		return "models[0]." + path
	}
	return path
}

func assertFieldErrorPath(t *testing.T, err error, wantPath string) {
	t.Helper()
	var fe *FieldError
	if !errors.As(err, &fe) {
		t.Fatalf("expected *FieldError for path %q, got %T: %v", wantPath, err, err)
	}
	if fe.Path != wantPath {
		t.Fatalf("FieldError.Path = %q, want %q (err: %v)", fe.Path, wantPath, err)
	}
}

func configWithScalarValue(t *testing.T, scope, path string, val any) ClientProviderConfig {
	t.Helper()
	root := map[string]any{}
	target := root
	if scope == ClientConfigScopeModel {
		model := map[string]any{"id": "test-model"}
		root["models"] = []any{model}
		target = model
	}
	setNestedMapValue(target, strings.Split(path, "."), val)
	raw, err := json.Marshal(root)
	must.NoErr(t, err)
	var cfg ClientProviderConfig
	must.NoErr(t, json.Unmarshal(raw, &cfg))
	return cfg
}

func configWithNumericValue(t *testing.T, scope, path, kind string, val float64) ClientProviderConfig {
	t.Helper()
	if kind == "int" {
		return configWithScalarValue(t, scope, path, int64(val))
	}
	return configWithScalarValue(t, scope, path, val)
}

func setNestedMapValue(m map[string]any, parts []string, val any) {
	if len(parts) == 1 {
		m[parts[0]] = val
		return
	}
	next, ok := m[parts[0]].(map[string]any)
	if !ok {
		next = map[string]any{}
		m[parts[0]] = next
	}
	setNestedMapValue(next, parts[1:], val)
}
