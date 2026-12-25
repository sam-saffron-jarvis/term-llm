package config

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAgySafeCompatibilityAndProxyMerge(t *testing.T) {
	yes, no := true, false
	for _, safe := range []*bool{&yes, &no} {
		must.NoErr(t, ValidateProviderCompatibility("work", &ProviderConfig{Type: ProviderTypeAgyBin, Safe: safe}))
		if err := ValidateProviderCompatibility("work", &ProviderConfig{Type: ProviderTypeClaudeBin, Safe: safe}); err == nil {
			t.Fatal("safe accepted on claude-bin")
		}
	}
	for _, safe := range []*bool{nil, &yes, &no} {
		pc := ProviderConfig{Type: ProviderTypeAgyBin, Safe: safe}
		mergeDiscoveredProtocolFields(&pc, proxyprofile.ClientProviderConfig{}, func(string, bool) bool { return false })
		if pc.Safe != safe {
			t.Fatal("discovery changed local safe mode")
		}
	}
	pc := ProviderConfig{Type: ProviderTypeAgyBin, Safe: &yes, ProxyBinding: "https://proxy.example/work"}
	for _, err := range []error{ValidateProviderCompatibility("work", &pc), pc.ResolveCredentials("work"), pc.ResolveForInference()} {
		must.NoErr(t, err)
	}
}

func TestRemovedAgyModeWarnsOnlyOnce(t *testing.T) {
	warnLegacyAgy = sync.Once{}
	log := t.TempDir()
	closeLog, err := runtimeoutput.Start(log)
	must.NoErr(t, err)
	defer closeLog()
	for _, value := range []bool{true, false, false} {
		must.NoErr(t, ValidateProviderCompatibility("agy-bin", &ProviderConfig{Safe: &value}))
	}
	data, err := os.ReadFile(filepath.Join(log, "tui.log"))
	if err != nil || strings.Count(string(data), "legacy mode was removed and ACP is used") != 1 {
		t.Fatalf("warnings: %s (%v)", data, err)
	}
}

func TestAgySafeConfigLoadsOptInAndNilDefault(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	path, err := GetConfigPath()
	must.NoErr(t, err)
	must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
	data := `providers:
  agy-bin:
    safe: true
  legacy:
    type: agy-bin
    safe: false
  omitted:
    type: agy-bin
`
	must.NoErr(t, os.WriteFile(path, []byte(data), 0600))
	cfg, err := Load()
	must.NoErr(t, err)
	if value := cfg.Providers["agy-bin"].Safe; value == nil || !*value {
		t.Fatal("opt-in not loaded")
	}
	if value := cfg.Providers["legacy"].Safe; value == nil || *value {
		t.Fatal("explicit false not loaded")
	}
	omitted := cfg.Providers["omitted"]
	if omitted.Safe != nil {
		t.Fatal("nil default changed")
	}
	must.NoErr(t, Save(cfg), "Save")
	reloaded, err := Load()
	must.NoErr(t, err, "reload after Save")
	if value := reloaded.Providers["legacy"].Safe; value == nil || *value {
		t.Fatal("Save lost explicit safe: false")
	}
	if value := reloaded.Providers["agy-bin"].Safe; value == nil || !*value {
		t.Fatal("Save lost explicit safe: true")
	}
	if reloaded.Providers["omitted"].Safe != nil {
		t.Fatal("Save materialized nil safe")
	}
}
