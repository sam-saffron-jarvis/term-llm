package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/embedding"
	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const embedTestModel = "Qwen/Qwen3-Embedding-8B"

func TestNamedEmbeddingProviderThroughProxy(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.URL.Path != "/v1/embeddings" || r.Header.Get("Authorization") != "Bearer upstream-key" || !strings.Contains(string(body), embedTestModel) {
			t.Errorf("upstream request = %s %v %s", r.URL.Path, r.Header, body)
		}
		_, _ = w.Write([]byte(`{"model":"served","data":[{"index":0,"embedding":[1,2,3]}]}`))
	}))
	defer up.Close()

	create := func(name, model string, want int) {
		t.Helper()
		in := providerCreateInput{
			Revision: s.snap.revision, Name: name, Preset: "openai-embeddings", Model: model, Value: "upstream-key",
			Routes: []providerplan.RouteInput{{Name: name, Upstream: up.URL + "/v1", AllowHTTP: true}},
		}
		proxyResponse[map[string]any](t, adminRequest(s, "POST", "providers", in, cookie, csrf), want)
	}
	create("tei", "", 400)
	create("ollama", embedTestModel, 400)
	create("tei", embedTestModel, 201)

	state := proxyResponse[struct {
		Providers []adminProviderInfo `json:"providers"`
		Routes    []adminRouteInfo    `json:"routes"`
	}](t, adminRequest(s, "GET", "state", nil, cookie, csrf), 200)
	if p := state.Providers[0]; p.Family != "embeddings" || p.Config == nil || p.Config.Model != embedTestModel || !p.Testable {
		t.Fatalf("provider state = %+v", p)
	}
	if serves := state.Routes[0].Serves; !slices.Equal(serves, []string{"embed: tei"}) {
		t.Fatalf("serves = %v", serves)
	}
	if result := s.checkProvider(httptest.NewRequest("POST", "/", nil), s.snap, "tei", checkOptions{}, false); !result.OK {
		t.Fatalf("provider test = %+v", result)
	}

	_, token, err := s.store.createCaller("worker", []string{"tei"}, s.snap)
	must.NoErr(t, err)
	proxyResponse[map[string]any](t, adminRequest(s, "PUT", "defaults", map[string]any{
		"revision": s.snap.revision, "defaults": map[string]string{"embed": "tei"},
	}, cookie, csrf), 200)
	server := httptest.NewServer(s)
	defer server.Close()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	must.NoErr(t, os.MkdirAll(filepath.Join(home, "term-llm"), 0o700))
	yml := "proxy: {url: " + server.URL + ", token: " + token + "}\n" // The proxy default selects the provider.
	must.NoErr(t, os.WriteFile(filepath.Join(home, "term-llm", "config.yaml"), []byte(yml), 0o600))
	cfg, err := config.Load()
	must.NoErr(t, err)
	p, err := embedding.NewEmbeddingProvider(cfg, "")
	must.NoErr(t, err)
	result, err := p.Embed(t.Context(), embedding.EmbedRequest{Texts: []string{"embed me"}})
	if err != nil || result.Dimensions != 3 || p.DefaultModel() != embedTestModel {
		t.Fatalf("embed = %+v, %v", result, err)
	}

	// Released clients reject the whole catalog if this provider is listed.
	names, defaults := proxyprofile.EmbeddingNamesCapability, proxyprofile.EmbeddingDefaultCapability
	for caps, want := range map[string][2]bool{"": {}, "classification-names": {}, names: {true, false}, names + ", " + defaults: {true, true}} {
		r := httptest.NewRequest(http.MethodGet, "/_proxy/client/v2/providers", nil)
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(proxyprofile.ClassificationDiscoveryHeader, caps)
		w := webtest.Serve(s.ServeHTTP, r)
		var out struct {
			Providers []clientProviderInfo             `json:"providers"`
			Defaults  map[string]clientProviderDefault `json:"defaults"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || (len(out.Providers) == 1) != want[0] || (out.Defaults["embed"].Route == "tei") != want[1] {
			t.Errorf("capabilities %q returned %+v, %v", caps, out, err)
		}
	}
}

func TestNamedEmbeddingProviderShape(t *testing.T) {
	preset, _ := routePresetByID("openai-embeddings")
	for name, tc := range map[string]struct {
		edit  func(*Config)
		valid bool
	}{
		"model":    {func(*Config) {}, true},
		"no model": {func(c *Config) { c.Providers["tei"] = Provider{} }, true},
		"chat setting": {func(c *Config) {
			c.Providers["tei"] = Provider{Client: &proxyprofile.ClientProviderConfig{Model: "m", ContextWindow: 1}}
		}, false},
		"websocket": {func(c *Config) { c.Routes[0].WebSocket = true }, false},
		"two routes": {func(c *Config) {
			c.Routes = append(c.Routes, preset.NewRoute("tei", "other", ""))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			c := Config{
				Providers: map[string]Provider{"tei": {Client: &proxyprofile.ClientProviderConfig{Model: "m"}}},
				Routes:    []Route{preset.NewRoute("tei", "tei", "")},
			}
			tc.edit(&c)
			if err := validateConfigStructure(c); (err == nil) != tc.valid {
				t.Fatalf("valid = %v, got %v", tc.valid, err)
			}
		})
	}
	var cfg Config
	if err := addProvider(&cfg, providerCreateInput{Name: "chat", Preset: "openai-compatible", Model: "m"}); err == nil {
		t.Fatal("a chat preset accepted an embedding model")
	}
}
