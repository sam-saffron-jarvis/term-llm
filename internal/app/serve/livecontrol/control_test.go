package livecontrol

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/tools"
)

// TestLiveRouterEngineExposesExactlyTheControlTools pins the lane's whole reach. A
// registered schema grants no authority — each control tool still demands the
// host-built context — but the surface itself is part of the lane's contract, so both
// the registry and the engine's allowlist are asserted to hold nothing else.
func TestLiveRouterEngineExposesExactlyTheControlTools(t *testing.T) {
	engine, specs := newLiveControlEngine(mockprovider.NewMockProvider("mock"), &workspaceHandoff{cancel: func() {}}, &controlActivity{})
	if names := toolSpecNames(core.Request{Tools: specs}); !slices.Equal(names, liveControlToolNames()) {
		t.Fatalf("router tools = %v, want %v", names, liveControlToolNames())
	}
	allowed, present := engine.AllowedToolsFilter()
	if !present {
		t.Fatal("the router engine has no allowlist, so a tool registered later would be callable")
	}
	slices.Sort(allowed)
	want := slices.Clone(liveControlToolNames())
	slices.Sort(want)
	if !slices.Equal(allowed, want) {
		t.Fatalf("router allowlist = %v, want %v", allowed, want)
	}
	registered := make([]string, 0, len(specs))
	for _, spec := range engine.Tools().AllSpecs() {
		registered = append(registered, spec.Name)
	}
	slices.Sort(registered)
	if !slices.Equal(registered, want) {
		t.Fatalf("router registry = %v, want %v", registered, want)
	}
	// Nothing else can be executed even if a provider hallucinates the name.
	for _, name := range []string{"read_file", "shell", "spawn_agent", tools.HubDelegateToolName} {
		if _, ok := engine.Tools().Get(name); ok {
			t.Fatalf("the routing turn can reach %s", name)
		}
	}
}

// TestLiveRouterAnswerIsClippedForSpeech keeps a runaway answer inside the
// transport's append budget, so the voice model is not handed a transcript of tool
// output to read aloud.
func TestLiveRouterAnswerIsClippedForSpeech(t *testing.T) {
	long := strings.Repeat("a very long spoken answer ", 40)
	clipped := liveControlClipAnswer(long)
	if len(clipped) > liveControlAnswerLimitBytes+len("…") {
		t.Fatalf("clipped answer is %d bytes", len(clipped))
	}
	if !strings.HasSuffix(clipped, "…") {
		t.Fatalf("clipped answer does not read as truncated: %q", clipped)
	}
	if short := liveControlClipAnswer("Switched to session #42."); short != "Switched to session #42." {
		t.Fatalf("short answer changed: %q", short)
	}
	// A multi-byte answer must not be cut mid-rune: the transport would send invalid
	// UTF-8 to the voice model.
	multibyte := liveControlAnswerClippingKeepsRunes()
	if !utf8.ValidString(multibyte) {
		t.Fatalf("clipped answer is not valid UTF-8: %q", multibyte)
	}
}

// liveControlAnswerClippingKeepsRunes is the multi-byte clipping case, split out so
// the assertion above reads as one claim.
func liveControlAnswerClippingKeepsRunes() string {
	return liveControlClipAnswer(strings.Repeat("é", liveControlAnswerLimitBytes))
}

// controlToolNames are the call-scoped tools that belong to the routing lane and
// must never be attached to a delegated chat turn.
func controlToolNames() []string {
	return []string{tools.SessionDirectoryToolName, tools.LiveSwitchSessionToolName, ListModelsToolName, SwitchModelToolName, tools.LiveNewSessionToolName, tools.LiveSettingsToolName}
}

// liveControlToolNames is the whole surface one routing turn is offered: the
// call-scoped control tools and the host-local handoff.
func liveControlToolNames() []string {
	return append(controlToolNames(), PassToWorkspaceToolName)
}

func toolSpecNames(request core.Request) []string {
	names := make([]string, 0, len(request.Tools))
	for _, spec := range request.Tools {
		names = append(names, spec.Name)
	}
	return names
}

// toolResultText returns the content of the named tool's result in a recorded
// request, which is what the router saw when it called that tool.
