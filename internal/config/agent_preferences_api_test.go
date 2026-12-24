package config

import (
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestReadAgentPreferencesMissingConfigDoesNotCreateFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)

	snap, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatalf("ReadAgentPreferences: %v", err)
	}
	if snap.Revision == "" {
		t.Fatal("expected non-empty revision for empty preferences")
	}
	if snap.Values != (AgentPreferenceValues{}) {
		t.Fatalf("values = %+v, want empty", snap.Values)
	}
	if _, err := os.Stat(filepath.Join(home, "term-llm", "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("ReadAgentPreferences created config.yaml: %v", err)
	}
}

func TestUpdateAgentPreferencesRoundTripAndPreservesUnrelatedConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	initial := `# top comment
default_provider: debug
providers:
  secret_provider:
    api_key: $(echo should-never-run)
agents:
  use_builtin: true # keep builtin flag
  preferences:
    developer:
      allowed_models: [debug:allowed]
      shell_allow: ["git status"]
      shell_auto_run: false
      spawn_max_parallel: 3
    other:
      model: untouched-model
`
	path := writeTestConfig(t, home, initial)

	first, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatalf("ReadAgentPreferences: %v", err)
	}
	// Hidden policy keys must not be exposed in Values.
	if first.Values != (AgentPreferenceValues{}) {
		t.Fatalf("initial exposed values = %+v, want empty", first.Values)
	}

	res, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		Provider:           AgentPreferenceField[string]{Set: true, Value: "chatgpt"},
		Model:              AgentPreferenceField[string]{Set: true, Value: "gpt-5"},
		MaxTurns:           AgentPreferenceField[int]{Set: true, Value: 42},
		Search:             AgentPreferenceField[bool]{Set: true, Value: false},
		ToolsEnabled:       AgentPreferenceField[[]string]{Set: true, Value: []string{"read_file", "grep"}},
		MCP:                AgentPreferenceField[[]string]{Set: true, Value: []string{}},
		SpawnAllowedAgents: AgentPreferenceField[[]string]{Set: true, Value: []string{"codebase"}},
	}, first.Revision)
	if err != nil {
		t.Fatalf("UpdateAgentPreferences: %v", err)
	}
	if !res.Changed || res.Snapshot.Revision == first.Revision {
		t.Fatalf("expected changed snapshot with new revision: %+v", res)
	}
	if res.Snapshot.Values.MCP == nil || len(*res.Snapshot.Values.MCP) != 0 {
		t.Fatalf("mcp = %v, want explicit empty slice", res.Snapshot.Values.MCP)
	}
	// Verify both json v1 and json v2 preserve `"mcp":[]` and `"search":false`.
	for name, marshal := range map[string]func(any) ([]byte, error){
		"json/v1": json.Marshal,
		"json/v2": func(v any) ([]byte, error) { return jsonv2.Marshal(v) },
	} {
		raw, err := marshal(res.Snapshot)
		if err != nil {
			t.Fatalf("%s marshal: %v", name, err)
		}
		if !strings.Contains(string(raw), `"mcp":[]`) || !strings.Contains(string(raw), `"search":false`) {
			t.Fatalf("%s marshaled = %s, want mcp:[] and search:false", name, raw)
		}
	}

	// Clearing all exposed keys preserves comments, unrelated config, other agents,
	// and hidden policy keys (and does NOT prune developer while policy keys remain).
	cleared, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		Provider:           AgentPreferenceField[string]{Clear: true},
		Model:              AgentPreferenceField[string]{Clear: true},
		MaxTurns:           AgentPreferenceField[int]{Clear: true},
		Search:             AgentPreferenceField[bool]{Clear: true},
		ToolsEnabled:       AgentPreferenceField[[]string]{Clear: true},
		MCP:                AgentPreferenceField[[]string]{Clear: true},
		SpawnAllowedAgents: AgentPreferenceField[[]string]{Clear: true},
	}, res.Snapshot.Revision)
	if err != nil {
		t.Fatalf("clear exposed keys: %v", err)
	}
	if cleared.Snapshot.Values != (AgentPreferenceValues{}) || cleared.Snapshot.Revision != first.Revision {
		t.Fatalf("after clear snapshot = %+v, want empty/%s", cleared.Snapshot, first.Revision)
	}
	rawBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	gotText := string(rawBytes)
	for _, want := range []string{
		"# top comment",
		"# keep builtin flag",
		"api_key: $(echo should-never-run)",
		"allowed_models:",
		"shell_allow:",
		"shell_auto_run: false",
		"spawn_max_parallel: 3",
		"untouched-model",
	} {
		if !strings.Contains(gotText, want) {
			t.Fatalf("config.yaml lost %q:\n%s", want, gotText)
		}
	}
}

func TestUpdateAgentPreferencesEnforcesMutualExclusionAndConflict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	path := writeTestConfig(t, home, "agents:\n  preferences:\n    developer:\n      tools_enabled: [read_file]\n")

	snap, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatal(err)
	}
	// Setting tools_disabled without clearing tools_enabled must fail.
	if _, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		ToolsDisabled: AgentPreferenceField[[]string]{Set: true, Value: []string{"shell"}},
	}, snap.Revision); !errors.Is(err, ErrInvalidAgentPreference) {
		t.Fatalf("expected invalid error when tools_enabled already set, got %v", err)
	}
	// Clearing tools_enabled while setting tools_disabled succeeds.
	switched, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		ToolsEnabled:  AgentPreferenceField[[]string]{Clear: true},
		ToolsDisabled: AgentPreferenceField[[]string]{Set: true, Value: []string{"shell"}},
	}, snap.Revision)
	if err != nil {
		t.Fatalf("switch tools_enabled -> tools_disabled: %v", err)
	}
	if switched.Snapshot.Values.ToolsEnabled != nil || !reflect.DeepEqual(*switched.Snapshot.Values.ToolsDisabled, []string{"shell"}) {
		t.Fatalf("switched values = %+v", switched.Snapshot.Values)
	}

	// Stale revision fails with ErrAgentPreferenceConflict and leaves file untouched.
	before, _ := os.ReadFile(path)
	if _, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		Model: AgentPreferenceField[string]{Set: true, Value: "stale"},
	}, snap.Revision); !errors.Is(err, ErrAgentPreferenceConflict) {
		t.Fatalf("stale update error = %v, want ErrAgentPreferenceConflict", err)
	}
	after, _ := os.ReadFile(path)
	if string(after) != string(before) {
		t.Fatal("conflicting update modified config.yaml")
	}
}

func TestUpdateAgentPreferencesConcurrentConflict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	snap, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, model := range []string{"model-a", "model-b"} {
		wg.Add(1)
		go func(m string) {
			defer wg.Done()
			_, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
				Model: AgentPreferenceField[string]{Set: true, Value: m},
			}, snap.Revision)
			errs <- err
		}(model)
	}
	wg.Wait()
	close(errs)

	var okCount, conflictCount int
	for err := range errs {
		switch {
		case err == nil:
			okCount++
		case errors.Is(err, ErrAgentPreferenceConflict):
			conflictCount++
		default:
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if okCount != 1 || conflictCount != 1 {
		t.Fatalf("concurrent updates: ok=%d conflict=%d, want 1 and 1", okCount, conflictCount)
	}
}

func TestUpdateAgentPreferencesUsesExistingConfigYML(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	dir := filepath.Join(home, "term-llm")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	ymlPath := filepath.Join(dir, "config.yml")
	if err := os.WriteFile(ymlPath, []byte("default_provider: debug\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	snap, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
		Model: AgentPreferenceField[string]{Set: true, Value: "yml-model"},
	}, snap.Revision); err != nil {
		t.Fatalf("UpdateAgentPreferences: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "config.yaml")); !os.IsNotExist(err) {
		t.Fatal("created shadowing config.yaml instead of updating config.yml")
	}
	data, err := os.ReadFile(ymlPath)
	if err != nil || !strings.Contains(string(data), "yml-model") {
		t.Fatalf("config.yml = %q, %v", data, err)
	}
}

func TestAgentPreferencesGuardsYAMLAnchorsAliasesAndMerges(t *testing.T) {
	for _, tc := range []struct {
		name      string
		yaml      string
		readFails bool
	}{
		{
			name:      "shared anchor on agent preferences entry",
			yaml:      "agents:\n  preferences:\n    developer: &dev_prefs\n      model: m1\n    reviewer: *dev_prefs\n",
			readFails: false,
		},
		{
			name:      "alias for agent entry",
			yaml:      "defaults: &base\n  model: m1\nagents:\n  preferences:\n    developer: *base\n",
			readFails: true,
		},
		{
			name:      "merge key inside agent entry",
			yaml:      "defaults: &base\n  model: m1\nagents:\n  preferences:\n    developer:\n      <<: *base\n      provider: chatgpt\n",
			readFails: true,
		},
		{
			name:      "anchor on preferences mapping",
			yaml:      "agents:\n  preferences: &all_prefs\n    developer:\n      model: m1\n",
			readFails: false,
		},
		{
			name:      "anchor on scalar value",
			yaml:      "agents:\n  preferences:\n    developer:\n      model: &shared_model m1\n",
			readFails: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("XDG_CONFIG_HOME", home)
			path := writeTestConfig(t, home, tc.yaml)

			snap, err := ReadAgentPreferences("developer")
			if tc.readFails {
				if !errors.Is(err, ErrUnsupportedAgentPreferenceYAML) {
					t.Fatalf("ReadAgentPreferences err = %v, want ErrUnsupportedAgentPreferenceYAML", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadAgentPreferences: %v", err)
			}
			_, err = UpdateAgentPreferences("developer", AgentPreferencePatch{
				Model: AgentPreferenceField[string]{Set: true, Value: "changed"},
			}, snap.Revision)
			if !errors.Is(err, ErrUnsupportedAgentPreferenceYAML) {
				t.Fatalf("UpdateAgentPreferences err = %v, want ErrUnsupportedAgentPreferenceYAML", err)
			}
			after, _ := os.ReadFile(path)
			if string(after) != tc.yaml {
				t.Fatalf("guarded YAML was modified:\n%s", after)
			}
		})
	}

	// Unrelated anchors outside agents.preferences remain supported and preserved.
	t.Run("unrelated anchor outside agents is preserved", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", home)
		body := "providers:\n  a: &prov\n    model: m1\n  b: *prov\n"
		path := writeTestConfig(t, home, body)
		snap, err := ReadAgentPreferences("developer")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateAgentPreferences("developer", AgentPreferencePatch{
			Model: AgentPreferenceField[string]{Set: true, Value: "m2"},
		}, snap.Revision); err != nil {
			t.Fatalf("UpdateAgentPreferences with unrelated anchor: %v", err)
		}
		after, _ := os.ReadFile(path)
		if !strings.Contains(string(after), "&prov") || !strings.Contains(string(after), "*prov") || !strings.Contains(string(after), "m2") {
			t.Fatalf("unrelated anchor corrupted:\n%s", after)
		}
	})
}

func TestApplyAgentPreferencePatchPreservesHiddenPolicies(t *testing.T) {
	autoRun := false
	maxParallel := 2
	cur := AgentPreference{
		Provider:         "debug",
		AllowedModels:    []string{"debug:allowed"},
		ShellAllow:       []string{"git status"},
		ShellAutoRun:     &autoRun,
		SpawnMaxParallel: &maxParallel,
	}
	next, keep := ApplyAgentPreferencePatch(cur, AgentPreferencePatch{
		Provider: AgentPreferenceField[string]{Clear: true},
		MaxTurns: AgentPreferenceField[int]{Set: true, Value: 50},
	})
	if !keep {
		t.Fatal("expected preference to remain present")
	}
	if next.Provider != "" || next.MaxTurns == nil || *next.MaxTurns != 50 {
		t.Fatalf("patched fields = %+v", next)
	}
	if !reflect.DeepEqual(next.AllowedModels, []string{"debug:allowed"}) ||
		!reflect.DeepEqual(next.ShellAllow, []string{"git status"}) ||
		next.ShellAutoRun == nil || *next.ShellAutoRun != false ||
		next.SpawnMaxParallel == nil || *next.SpawnMaxParallel != 2 {
		t.Fatalf("hidden policy fields changed: %+v", next)
	}
}

func TestUpdateAgentPreferencesPreservesMultiDocumentConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	snap, err := ReadAgentPreferences("developer")
	if err != nil {
		t.Fatal(err)
	}
	for _, tail := range []string{"second: document\n", "broken: [\n", ""} {
		original := "default_provider: debug\n---\n" + tail
		path := writeTestConfig(t, home, original)
		_, err := UpdateAgentPreferences("developer", AgentPreferencePatch{Model: AgentPreferenceField[string]{Set: true, Value: "fast"}}, snap.Revision)
		if err == nil {
			t.Error("accepted multi-document config")
		}
		if got, err := os.ReadFile(path); err != nil || string(got) != original {
			t.Fatalf("unexpected rewrite: %q (%v)", got, err)
		}
	}
}
