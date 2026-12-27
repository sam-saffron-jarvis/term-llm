package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"gopkg.in/yaml.v3"
)

func loadSpillYAML(t *testing.T, body string) (*Config, error) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	if body != "" {
		path, err := GetConfigPath()
		must.NoErr(t, err)
		must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0o700))
		must.NoErr(t, os.WriteFile(path, []byte(body), 0o600))
	}
	return Load()
}

func TestSpillConfigDefaultsAndExplicitFalse(t *testing.T) {
	if !(&Config{}).SpillEnabled() {
		t.Fatal("zero-value Config.SpillEnabled() = false, want true")
	}
	if !IsKnownKey("tools.spill.enabled") {
		t.Fatal("tools.spill.enabled is not a known key")
	}
	if got, ok := GetDefaults()["tools.spill.enabled"]; !ok || got != true {
		t.Fatalf("default tools.spill.enabled = %v (%v), want true", got, ok)
	}

	cfg, err := loadSpillYAML(t, "")
	must.NoErr(t, err)
	if !cfg.SpillEnabled() {
		t.Fatal("loaded default SpillEnabled() = false, want true")
	}

	disabled, err := loadSpillYAML(t, "tools:\n  spill:\n    enabled: false\n")
	must.NoErr(t, err)
	if disabled.SpillEnabled() {
		t.Fatal("explicit false SpillEnabled() = true, want false")
	}

	data, err := yaml.Marshal(map[string]any{"tools": map[string]any{"spill": disabled.Tools.Spill}})
	must.NoErr(t, err)
	if !strings.Contains(string(data), "enabled: false") {
		t.Fatalf("explicit false lost during serialization:\n%s", data)
	}
	roundTrip, err := loadSpillYAML(t, string(data))
	must.NoErr(t, err)
	if roundTrip.SpillEnabled() {
		t.Fatal("round-tripped SpillEnabled() = true, want false")
	}
}
