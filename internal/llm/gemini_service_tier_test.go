package llm

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// service_tier works the same in a local provider block and in the client
// config of a credential proxy. A local value wins.
func TestGeminiServiceTierFromConfig(t *testing.T) {
	for _, tc := range []struct{ name, local, want string }{
		{"proxy client config", "", "flex"},
		{"local override", "service_tier: priority", "priority"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var path string
			var wire struct{ ServiceTier string }
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/_proxy/client/v2/providers" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"revision":1,"providers":[{"id":"gemini-flex","family":"inference","routes":[{"name":"gemini-flex","profile":"gemini","local_prefix":"/gemini-flex/"}],"config":{"type":"gemini","model":"gemini-4-hydrogen","service_tier":"flex"}}]}`)
					return
				}
				path = r.URL.Path
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, `data: {"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}`+"\n\n")
			}))
			defer srv.Close()

			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", home)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "cache"))
			must.NoErr(t, os.MkdirAll(filepath.Join(home, "term-llm"), 0o700))
			body := "proxy:\n  url: " + srv.URL + "\n  token: sk-tlp-" + strings.Repeat("b", 64) + "\n  providers: [gemini-flex]\n"
			if tc.local != "" {
				body += "providers:\n  gemini-flex:\n    " + tc.local + "\n"
			}
			must.NoErr(t, os.WriteFile(filepath.Join(home, "term-llm", "config.yaml"), []byte(body), 0o600))
			cfg, err := config.Load()
			must.NoErr(t, err)
			provider, err := NewProviderByNameNoRetry(cfg, "gemini-flex", "")
			must.NoErr(t, err)
			stream, err := provider.Stream(t.Context(), core.Request{Messages: []core.Message{core.UserText("hi")}})
			must.NoErr(t, err)
			if text, err := readToEnd(stream); text != "ok" || err != nil {
				t.Fatalf("received %q, %v", text, err)
			}
			if !strings.HasPrefix(path, "/gemini-flex/") || !strings.HasSuffix(path, "models/gemini-4-hydrogen:streamGenerateContent") || wire.ServiceTier != tc.want {
				t.Errorf("sent %q to %s, want %q", wire.ServiceTier, path, tc.want)
			}
		})
	}
}
