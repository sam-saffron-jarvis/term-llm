package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProjectSkillScriptToolsDefaultsAndLoad(t *testing.T) {
	const key = "skills.allow_project_script_tools"
	if !IsKnownKey(key) || GetDefaults()[key] != false {
		t.Fatalf("%s must be a known key with default false", key)
	}
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{"omitted", "skills: {}\n", false},
		{"enabled", "skills:\n  allow_project_script_tools: true\n", true},
		{"disabled", "skills:\n  allow_project_script_tools: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path, err := GetConfigPath()
			must.NoErr(t, err)
			must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must.NoErr(t, os.WriteFile(path, []byte(tc.content), 0o600))
			cfg, err := Load()
			must.NoErr(t, err)
			if cfg.Skills.AllowProjectScriptTools != tc.want {
				t.Fatalf("AllowProjectScriptTools = %t, want %t", cfg.Skills.AllowProjectScriptTools, tc.want)
			}
			// An unrelated config edit must preserve this security setting.
			must.NoErr(t, must.ErrOf(SetAgentPreference("developer", "provider", "debug")))
			roundTrip, err := Load()
			must.NoErr(t, err)
			if roundTrip.Skills.AllowProjectScriptTools != tc.want {
				t.Fatalf("round-trip AllowProjectScriptTools = %t, want %t", roundTrip.Skills.AllowProjectScriptTools, tc.want)
			}
		})
	}
}

// TestProjectSkillCodeModulesDefaultsAndLoad verifies that
// skills.allow_project_code_modules is a known key, defaults to false,
// is loaded from config, and is preserved through round-trip edits.
func TestProjectSkillCodeModulesDefaultsAndLoad(t *testing.T) {
	const key = "skills.allow_project_code_modules"
	if !IsKnownKey(key) {
		t.Fatalf("%s must be a known key", key)
	}
	if GetDefaults()[key] != false {
		t.Fatalf("%s default must be false, got %v", key, GetDefaults()[key])
	}
	for _, tc := range []struct {
		name, content string
		want          bool
	}{
		{"omitted", "skills: {}\n", false},
		{"enabled", "skills:\n  allow_project_code_modules: true\n", true},
		{"disabled", "skills:\n  allow_project_code_modules: false\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			path, err := GetConfigPath()
			must.NoErr(t, err)
			must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
			must.NoErr(t, os.WriteFile(path, []byte(tc.content), 0o600))
			cfg, err := Load()
			must.NoErr(t, err)
			if cfg.Skills.AllowProjectCodeModules != tc.want {
				t.Fatalf("AllowProjectCodeModules = %t, want %t", cfg.Skills.AllowProjectCodeModules, tc.want)
			}
			// An unrelated config edit must preserve this security setting.
			must.NoErr(t, must.ErrOf(SetAgentPreference("developer", "provider", "debug")))
			roundTrip, err := Load()
			must.NoErr(t, err)
			if roundTrip.Skills.AllowProjectCodeModules != tc.want {
				t.Fatalf("round-trip AllowProjectCodeModules = %t, want %t", roundTrip.Skills.AllowProjectCodeModules, tc.want)
			}
		})
	}
}

// TestAllowProjectCodeModulesIsolatedFromScriptTools verifies that enabling
// allow_project_code_modules does not affect allow_project_script_tools, and
// vice versa: they are independent security gates.
func TestAllowProjectCodeModulesIsolatedFromScriptTools(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := GetConfigPath()
	must.NoErr(t, err)
	must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
	content := "skills:\n  allow_project_code_modules: true\n  allow_project_script_tools: false\n"
	must.NoErr(t, os.WriteFile(path, []byte(content), 0o600))
	cfg, err := Load()
	must.NoErr(t, err)
	if !cfg.Skills.AllowProjectCodeModules {
		t.Fatal("AllowProjectCodeModules should be true")
	}
	if cfg.Skills.AllowProjectScriptTools {
		t.Fatal("AllowProjectScriptTools should be false (independent gate)")
	}
}
