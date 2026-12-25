package llm

import (
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/providerspec"
)

// A provider type declared in the leaf registry needs a config schema and models.
// The factory package checks its constructor.
func TestProviderSpecsComplete(t *testing.T) {
	fields := make(map[string]bool)
	for _, field := range config.ProviderKeySpecs() {
		fields[field.Path] = true
	}
	if !fields["type"] || !fields["model"] {
		t.Fatal("provider config schema is missing common fields")
	}
	for _, spec := range providerspec.Types() {
		if spec.Type == "" || spec.Name == "" {
			t.Fatalf("incomplete provider spec: %+v", spec)
		}
		if spec.Type != providerspec.TypeOpenAICompat {
			if _, ok := config.BuiltinProviderOfType(spec.Type); !ok {
				t.Errorf("%s has no config schema entry", spec.Type)
			}
		}
		for _, def := range spec.Defaults {
			if !fields[def.Path] {
				t.Errorf("%s default %s is absent from config schema", spec.Type, def.Path)
			}
		}
		if !spec.ListModels && (spec.ModelListing != providerspec.ModelListingCurated || len(ProviderModels[spec.Name]) == 0) {
			t.Errorf("%s has no model-listing behavior or curated models", spec.Type)
		}
	}
}

func TestEveryAvailabilityHasOneProbe(t *testing.T) {
	for _, kind := range providerspec.Availabilities() {
		if availabilityProbes[kind] == nil {
			t.Errorf("availability %q has no probe", kind)
		}
	}
	for kind := range availabilityProbes {
		if !slices.Contains(providerspec.Availabilities(), kind) {
			t.Errorf("probe for undefined availability %q", kind)
		}
	}
	for _, spec := range providerspec.Types() {
		if spec.Availability != "" && availabilityProbes[spec.Availability] == nil {
			t.Errorf("%s availability %q has no probe", spec.Name, spec.Availability)
		}
	}
}
