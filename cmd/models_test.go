package cmd

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestModelsRefreshFlag(t *testing.T) {
	t.Parallel()
	if flag := modelsCmd.Flags().Lookup("refresh"); flag == nil {
		t.Fatal("models command missing --refresh")
	}
}

func TestModelsFlagDefaults(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, value string }{
		{"provider", ""},
		{"json", "false"},
		{"refresh", "false"},
		{"stale", "false"},
	} {
		flag := modelsCmd.Flags().Lookup(tc.name)
		if flag == nil || flag.DefValue != tc.value {
			t.Errorf("%s default = %v, want %q", tc.name, flag, tc.value)
		}
	}
}

// TestModelsRunSeesParsedFlags guards against binding RunE to a copy of the
// options taken before Cobra parses flags (a value-receiver method value).
func TestModelsRunSeesParsedFlags(t *testing.T) {
	saved := modelsOptions
	t.Cleanup(func() {
		modelsOptions = saved
		_ = modelsCmd.Flags().Set("provider", "")
	})
	modelsOptions.LoadConfig = func() (*config.Config, error) {
		return &config.Config{DefaultProvider: "default-sentinel-provider"}, nil
	}
	must.NoErr(t, modelsCmd.Flags().Set("provider", "flag-sentinel-provider"))
	err := modelsCmd.RunE(modelsCmd, nil)
	if err == nil || !strings.Contains(err.Error(), "flag-sentinel-provider") {
		t.Fatalf("models ignored --provider: err = %v", err)
	}
}

// Exercise the bound command with native catalog responses, not the formatter alone.
func TestModelsGeminiCatalog(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var status atomic.Int32
	status.Store(http.StatusOK)
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.URL.Path != "/v1beta/models" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		code := int(status.Load())
		w.WriteHeader(code)
		if code == http.StatusOK {
			fmt.Fprint(w, `{"models":[{"name":"models/gemini-3-pro-preview","supportedGenerationMethods":["generateContent"]},{"name":"models/gemini-3-pro-preview-future","supportedGenerationMethods":["generateContent"]}]}`)
		}
	}))
	defer server.Close()
	pc := config.ProviderConfig{Type: config.ProviderTypeGemini, BaseURL: server.URL + "/v1beta", APIKey: "fixture-key"}
	saved := modelsOptions
	t.Cleanup(func() { modelsOptions = saved })
	modelsOptions.LoadConfig = func() (*config.Config, error) {
		return &config.Config{Providers: map[string]config.ProviderConfig{"work": pc}}, nil
	}
	resetMediaFlags(t, modelsCmd)
	run := func(stale, jsonOutput bool) (string, error) {
		// Parse all three bound flags each time; no invocation inherits a prior value.
		must.NoErr(t, modelsCmd.ParseFlags([]string{"--provider=work", "--stale=" + strconv.FormatBool(stale), "--json=" + strconv.FormatBool(jsonOutput)}))
		var err error
		out := captureStdout(t, func() { err = modelsCmd.RunE(modelsCmd, nil) })
		return out, err
	}
	out, err := run(false, false)
	if err != nil || !strings.Contains(out, "  gemini-3-pro-preview (effort: low, high)\n") || !strings.Contains(out, "  gemini-3-pro-preview-future\n") {
		t.Fatalf("text output %q, err %v", out, err)
	}
	type row struct {
		ID      string
		Efforts []string `json:"reasoning_efforts"`
	}
	checkJSON := func(stale bool, want []row) {
		t.Helper()
		out, err := run(stale, true)
		must.NoErr(t, err)
		var got []row
		must.NoErr(t, json.Unmarshal([]byte(out), &got))
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("stale=%t: models = %#v, want %#v", stale, got, want)
		}
	}
	live := []row{{"gemini-3-pro-preview", []string{"low", "high"}}, {"gemini-3-pro-preview-future", nil}}
	pc.Models = []string{"configured-only"}
	beforeLive := calls.Load()
	checkJSON(false, live) // even an explicit model list does not replace a live listing
	before := calls.Load()
	if before != beforeLive+1 {
		t.Fatal("default listing did not query configured endpoint")
	}
	checkJSON(true, []row{{ID: "configured-only"}})
	pc.Models = nil
	checkJSON(true, live)
	pc.APIKey = "other-fixture"
	out, err = run(true, false)
	if err == nil || strings.Contains(out, "gemini-3-pro-preview") {
		t.Fatalf("rotated key: output %q, err %v", out, err)
	}
	if calls.Load() != before {
		t.Fatal("stale listing contacted catalog")
	}
	pc.APIKey = "fixture-key" // live errors must not silently return this key's cached models
	status.Store(http.StatusServiceUnavailable)
	out, err = run(false, false)
	if err == nil || !strings.Contains(err.Error(), "503") || out != "" {
		t.Errorf("HTTP 503: output %q, error %v", out, err)
	}
}
