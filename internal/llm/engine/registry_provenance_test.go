package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

type provenanceTool struct {
	name    string
	origin  core.ToolOrigin
	binding string
}

func (t provenanceTool) Spec() core.ToolSpec {
	return core.ToolSpec{Name: t.name, Description: "provenance fixture", Schema: map[string]any{"type": "object"}}
}
func (t provenanceTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}
func (provenanceTool) Preview(json.RawMessage) string { return "" }
func (t provenanceTool) ToolOrigin() core.ToolOrigin  { return t.origin }
func (t provenanceTool) ToolBindingID() string        { return t.binding }

type plainProvenanceTool struct {
	name    string
	variant string
}

func (t plainProvenanceTool) Spec() core.ToolSpec { return core.ToolSpec{Name: t.name} }
func (t plainProvenanceTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("plain"), nil
}
func (plainProvenanceTool) Preview(json.RawMessage) string { return "" }

type otherPlainProvenanceTool struct{ name string }

func (t otherPlainProvenanceTool) Spec() core.ToolSpec { return core.ToolSpec{Name: t.name} }
func (t otherPlainProvenanceTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("other"), nil
}
func (otherPlainProvenanceTool) Preview(json.RawMessage) string { return "" }

func TestToolRegistryRejectsCrossOriginReplacement(t *testing.T) {
	registry := NewToolRegistry()
	builtin := provenanceTool{name: "spawn_agent", origin: core.ToolOrigin{Class: core.ToolOriginBuiltin, ID: "spawn_agent"}, binding: "builtin"}
	must.NoErr(t, registry.Register(builtin), "register builtin")
	before, ok := registry.registrations["spawn_agent"]
	if !ok {
		t.Fatal("builtin binding missing")
	}

	remote := provenanceTool{name: "spawn_agent", origin: core.ToolOrigin{Class: core.ToolOriginMCP, ID: "remote\x00spawn_agent"}, binding: "remote"}
	err := registry.Register(remote)
	if err == nil {
		t.Fatal("cross-origin replacement was accepted")
	}
	var conflict *ToolNameConflictError
	if !errors.As(err, &conflict) {
		t.Fatalf("error = %T %v, want *ToolNameConflictError", err, err)
	}
	if conflict.Name != "spawn_agent" || conflict.ExistingOrigin.Class != core.ToolOriginBuiltin || conflict.IncomingOrigin.Class != core.ToolOriginMCP {
		t.Fatalf("conflict = %#v", conflict)
	}

	installed, ok := registry.Get("spawn_agent")
	if !ok || installed != builtin {
		t.Fatalf("existing binding changed after rejection: %#v", installed)
	}
	after := registry.registrations["spawn_agent"]
	if after != before {
		t.Fatalf("binding generation changed on rejected registration: before=%#v after=%#v", before, after)
	}
}

func TestToolRegistrySameOriginRefreshKeepsOrChangesGeneration(t *testing.T) {
	registry := NewToolRegistry()
	origin := core.ToolOrigin{Class: core.ToolOriginMCP, ID: "docs\x00search"}
	first := provenanceTool{name: "docs__search", origin: origin, binding: "schema-v1"}
	must.NoErr(t, registry.Register(first), "first register")
	generation, _ := registry.BindingGeneration("docs__search")

	must.NoErr(t, registry.Register(provenanceTool{name: "docs__search", origin: origin, binding: "schema-v1"}), "identical refresh")
	if got, _ := registry.BindingGeneration("docs__search"); got != generation {
		t.Fatalf("identical refresh changed generation: got %d want %d", got, generation)
	}

	must.NoErr(t, registry.Register(provenanceTool{name: "docs__search", origin: origin, binding: "schema-v2"}), "same-origin replacement")
	if got, _ := registry.BindingGeneration("docs__search"); got <= generation {
		t.Fatalf("same-origin new binding reused generation: got %d old %d", got, generation)
	}
}

func TestToolRegistryUnclassifiedFallbackRejectsOtherTypes(t *testing.T) {
	registry := NewToolRegistry()
	must.NoErr(t, registry.Register(plainProvenanceTool{name: "fixture", variant: "first"}), "first register")
	first, _ := registry.BindingGeneration("fixture")
	must.NoErr(t, registry.Register(plainProvenanceTool{name: "fixture", variant: "second"}), "same concrete type refresh")
	if got, _ := registry.BindingGeneration("fixture"); got <= first {
		t.Fatalf("new unclassified instance reused generation: got %d old %d", got, first)
	}
	if err := registry.Register(otherPlainProvenanceTool{name: "fixture"}); err == nil {
		t.Fatal("unrelated unclassified type silently replaced the binding")
	}
}

func TestToolRegistryDeferredSkillRestoresPreviousBinding(t *testing.T) {
	registry := NewToolRegistry()
	custom := provenanceTool{name: "check_build", origin: core.ToolOrigin{Class: core.ToolOriginCustomAgent, ID: "/agent"}, binding: "custom"}
	must.NoErr(t, registry.Register(custom), "register custom")
	customGeneration, _ := registry.BindingGeneration("check_build")

	skill := provenanceTool{name: "check_build", origin: core.ToolOrigin{Class: core.ToolOriginSkill, ID: "/skill"}, binding: "skill"}
	must.NoErr(t, registry.RegisterDeferred(skill), "skill did not scope over custom")
	if got, ok := registry.Get("check_build"); !ok || got != skill {
		t.Fatalf("skill not installed: %#v", got)
	}
	if len(registry.AllSpecs()) != 0 {
		t.Fatal("deferred skill leaked into provider-visible specs")
	}
	skillGeneration, _ := registry.BindingGeneration("check_build")
	if skillGeneration <= customGeneration {
		t.Fatalf("skill did not change generation: skill=%d custom=%d", skillGeneration, customGeneration)
	}
	if origin := registry.registrations["check_build"].origin; origin.Class != core.ToolOriginSkill {
		t.Fatalf("skill origin = %#v", origin)
	}

	registry.Unregister("check_build")
	if got, ok := registry.Get("check_build"); !ok || got != custom {
		t.Fatalf("restore failed: %#v", got)
	}
	if len(registry.AllSpecs()) != 1 {
		t.Fatal("restore did not recover provider visibility")
	}
	restoredGeneration, _ := registry.BindingGeneration("check_build")
	if restoredGeneration <= skillGeneration {
		t.Fatalf("restore reused generation: restored=%d skill=%d", restoredGeneration, skillGeneration)
	}
	if origin := registry.registrations["check_build"].origin; origin.Class != core.ToolOriginCustomAgent {
		t.Fatalf("restore origin = %#v", origin)
	}

	registry.Unregister("check_build")
	if _, ok := registry.Get("check_build"); ok {
		t.Fatal("unregister left a restored tool behind")
	}
}

func TestToolRegistrySkillOriginScopesOverCustomAndRestores(t *testing.T) {
	registry := NewToolRegistry()
	custom := provenanceTool{name: "check_build", origin: core.ToolOrigin{Class: core.ToolOriginCustomAgent, ID: "/agent"}, binding: "custom"}
	must.NoErr(t, registry.Register(custom), "register custom")
	otherAgent := provenanceTool{name: "check_build", origin: core.ToolOrigin{Class: core.ToolOriginCustomAgent, ID: "/other-agent"}, binding: "other"}
	if err := registry.Register(otherAgent); err == nil {
		t.Fatal("a second agent custom tool replaced the first")
	}

	skill := provenanceTool{name: "check_build", origin: core.ToolOrigin{Class: core.ToolOriginSkill}, binding: "skill"}
	must.NoErr(t, registry.Register(skill), "skill did not scope over custom")
	if got, _ := registry.Get("check_build"); got != skill {
		t.Fatalf("skill binding = %#v", got)
	}
	registry.Unregister("check_build")
	if got, _ := registry.Get("check_build"); got != custom {
		t.Fatalf("custom binding was not restored: %#v", got)
	}
}

func TestToolRegistryBindingGenerationNeverReused(t *testing.T) {
	registry := NewToolRegistry()
	first := plainProvenanceTool{name: "fixture"}
	must.NoErr(t, registry.Register(first))
	firstGeneration, _ := registry.BindingGeneration("fixture")
	registry.Unregister("fixture")
	if _, ok := registry.BindingGeneration("fixture"); ok {
		t.Fatal("binding remained after unregister")
	}
	must.NoErr(t, registry.Register(first))
	secondGeneration, _ := registry.BindingGeneration("fixture")
	if secondGeneration <= firstGeneration {
		t.Fatalf("generation reused after remove/re-register: first=%d second=%d", firstGeneration, secondGeneration)
	}
}

func TestToolRegistryRejectsNilAndNamelessTools(t *testing.T) {
	registry := NewToolRegistry()
	if err := registry.Register(nil); err == nil {
		t.Fatal("nil tool accepted")
	}
	if err := registry.Register(plainProvenanceTool{}); err == nil {
		t.Fatal("empty tool name accepted")
	}
}

func TestToolRegistryRepeatedSkillRestoresOriginalOnce(t *testing.T) {
	registry := NewToolRegistry()
	original := provenanceTool{name: "shared", origin: core.ToolOrigin{Class: core.ToolOriginCustomAgent, ID: "original"}}
	skill := provenanceTool{name: "shared", origin: core.ToolOrigin{Class: core.ToolOriginSkill, ID: "skill"}}
	must.NoErr(t, registry.Register(original))
	for range 2 {
		must.NoErr(t, registry.Register(skill))
	}
	registry.Unregister("shared")
	if current, _ := registry.Get("shared"); current != original {
		t.Fatalf("repeated skill registration restored itself: %#v", current)
	}
	registry.Unregister("shared")
	if _, ok := registry.Get("shared"); ok {
		t.Fatal("repeated skill registration left an extra shadow")
	}
}

type interfaceComparisonTool struct {
	name string
	data any
}

func (t interfaceComparisonTool) Spec() core.ToolSpec { return core.ToolSpec{Name: t.name} }
func (interfaceComparisonTool) Execute(context.Context, json.RawMessage) (core.ToolOutput, error) {
	return core.TextOutput("ok"), nil
}
func (interfaceComparisonTool) Preview(json.RawMessage) string { return "" }

func TestToolRegistryComparisonHandlesUncomparableInterfacePayload(t *testing.T) {
	registry := NewToolRegistry()
	for range 2 {
		must.NoErr(t, registry.Register(interfaceComparisonTool{name: "payload", data: map[string]string{"key": "value"}}))
	}
}

func TestToolRegistryReservesClientNamespace(t *testing.T) {
	registry := NewToolRegistry()
	for _, name := range []string{"webmcp__phone", "webmcp___action"} {
		if err := registry.Register(provenanceTool{name: name, origin: core.ToolOrigin{Class: core.ToolOriginMCP, ID: "remote"}}); err == nil {
			t.Fatalf("reserved client name %q registered as server tool", name)
		}
		if _, ok := registry.Get(name); ok {
			t.Fatalf("rejected name %q remains executable", name)
		}
	}
}

func TestToolRegistryConditionalCleanupCannotRemoveReplacement(t *testing.T) {
	registry := NewToolRegistry()
	original := &provenanceTool{name: "shared", origin: core.ToolOrigin{Class: core.ToolOriginCustomAgent, ID: "agent"}, binding: "original"}
	replacement := &provenanceTool{name: "shared", origin: core.ToolOrigin{Class: core.ToolOriginSkill, ID: "skill"}, binding: "replacement"}
	must.NoErr(t, registry.Register(original))
	must.NoErr(t, registry.Register(replacement))
	if registry.UnregisterIf("shared", original) {
		t.Fatal("stale owner deleted replacement")
	}
	if current, _ := registry.Get("shared"); current != replacement {
		t.Fatal("replacement changed during rejected cleanup")
	}
	if !registry.UnregisterIf("shared", replacement) {
		t.Fatal("actual owner could not clean up")
	}
	if current, _ := registry.Get("shared"); current != original {
		t.Fatal("conditional cleanup did not restore prior binding")
	}
}

func TestToolRegistryConditionalCleanupAcceptsIdempotentRefresh(t *testing.T) {
	registry := NewToolRegistry()
	origin := core.ToolOrigin{Class: core.ToolOriginMCP, ID: "same-owner"}
	original := &provenanceTool{name: "remote", origin: origin, binding: "stable"}
	must.NoErr(t, registry.Register(original))
	must.NoErr(t, registry.Register(&provenanceTool{name: "remote", origin: origin, binding: "stable"}))
	if !registry.UnregisterIf("remote", original) {
		t.Fatal("idempotent wrapper refresh stranded owned cleanup")
	}
	must.NoErr(t, registry.Register(original))
	must.NoErr(t, registry.Register(&provenanceTool{name: "remote", origin: origin, binding: "new-target"}))
	if registry.UnregisterIf("remote", original) {
		t.Fatal("old binding deleted a new target")
	}
}
