package llm

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
)

// Loading a config fills in built-in fast models and the proxy's client config,
// so a redirect must be checked against a loaded config, not a hand-built one.
func TestFastTargetFromLoadedConfig(t *testing.T) {
	gemini, openai := "gemini:"+ProviderFastModels["gemini"], "openai:"+ProviderFastModels["openai"]
	for _, tc := range []struct {
		name, local, proxy, want string
	}{
		{"built-in default", "", "", gemini},
		{"redirect uses the target's model", "fast_provider: openai", "", openai},
		{"redirect to itself keeps the default", "fast_provider: gemini", "", gemini},
		{"redirect with its model", "fast_provider: openai, fast_model: chosen", "", "openai:chosen"},
		{"model without redirect", "fast_model: chosen", "", "gemini:chosen"},
		{"proxy redirect", "", `"fast_provider":"openai"`, openai},
		{"proxy redirect with its model", "", `"fast_provider":"openai","fast_model":"chosen"`, "openai:chosen"},
		{"proxy model", "", `"fast_model":"chosen"`, "gemini:chosen"},
		{"local redirect leaves the proxy's Gemini model behind", "fast_provider: openai", `"fast_model":"gemini-chosen"`, openai},
		{"local and proxy agree on the redirect", "fast_provider: openai", `"fast_provider":"openai","fast_model":"chosen"`, "openai:chosen"},
		{"local setting undoes the proxy's redirect", "fast_provider: gemini", `"fast_provider":"openai","fast_model":"chosen"`, gemini},
		{"local model on the proxy's redirect", "fast_model: chosen", `"fast_provider":"openai"`, "openai:chosen"},
	} {
		for _, proxied := range []bool{false, true} {
			name := tc.name + "/direct"
			if proxied {
				name = tc.name + "/proxied"
			} else if tc.proxy != "" {
				continue
			}
			t.Run(name, func(t *testing.T) {
				body := "default_provider: gemini\nproviders:\n  gemini: {" + tc.local + "}\n"
				if proxied {
					body += fastTargetProxy(t, tc.proxy)
				}
				cfg := loadFastTargetConfig(t, body)
				key, model, ok := ResolveFastTarget(cfg, "gemini")
				if got := key + ":" + model; !ok || got != tc.want {
					t.Fatalf("quick tasks use %s ok=%v, want %s", got, ok, tc.want)
				}
			})
		}
	}
}

// fastTargetProxy serves Gemini and OpenAI, with client settings for Gemini,
// and returns the config that uses it.
func fastTargetProxy(t *testing.T, settings string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/_proxy/client/v2/providers" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"revision":1,"providers":[
			{"id":"gemini","family":"inference","routes":[{"name":"gemini","profile":"gemini","local_prefix":"/gemini/"}],"config":{`+settings+`}},
			{"id":"openai","family":"inference","routes":[{"name":"openai","profile":"openai","local_prefix":"/openai/"}]}]}`)
	}))
	t.Cleanup(srv.Close)
	return "proxy:\n  url: " + srv.URL + "\n  token: sk-tlp-" + strings.Repeat("b", 64) + "\n"
}

func loadFastTargetConfig(t *testing.T, body string) *config.Config {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
	t.Setenv("GEMINI_API_KEY", "test-key")
	t.Setenv("OPENAI_API_KEY", "test-key")
	if err := os.MkdirAll(filepath.Join(home, "term-llm"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "term-llm", "config.yaml"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}
