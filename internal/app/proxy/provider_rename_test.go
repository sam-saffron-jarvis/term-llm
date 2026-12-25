package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyprofile"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func micros(n int64) *int64 { return &n }

// renameFixture has an embeddings server, a chat provider with a companion
// route and a provider whose name is built in.
func renameFixture(t *testing.T, s *Service, upstream string) (cookie *http.Cookie, csrf string) {
	t.Helper()
	cookie, csrf = loginAdmin(t, s)
	embed := route("tei", "/tei/", upstream+"/v1", "Authorization", "")
	embed.Provider, embed.Profile, embed.SetHeaders = "tei", "openai-embeddings", nil
	chat := route("chat", "/chat/", upstream+"/v1", "Authorization", "")
	chat.Provider, chat.Profile, chat.SetHeaders = "chat", "openai-compatible", nil
	jina := route("jina", "/jina/", upstream+"/jina", "Authorization", "")
	jina.Provider, jina.Profile, jina.SetHeaders = "jina", "jina", nil
	body := map[string]any{
		"revision": s.snap.revision, "routes": []Route{embed, chat, jina},
		"providers": map[string]Provider{
			"tei":  {Label: "tei", Client: &proxyprofile.ClientProviderConfig{Model: "m"}},
			"chat": {Label: "Chat"}, "jina": {Label: "Jina"},
		},
		"defaults": map[string]string{"embed": "tei"},
		"money": MoneySettings{Timezone: "UTC", Rates: []MoneyRate{{
			Provider: "tei", Model: "m", Currency: "USD", Source: "manual", AsOf: "2026-01-01", Input: micros(1), Output: micros(0),
		}}},
	}
	webtest.Status(t, adminRequest(s, "PUT", "config", body, cookie, csrf), 200, "save config")
	return cookie, csrf
}

func TestRenameProviderKeepsApprovalsAndSettings(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	defer up.Close()
	s := testService(t)
	cookie, csrf := renameFixture(t, s, up.URL)
	_, token, err := s.store.createCaller("approved", []string{"tei"}, s.snap)
	must.NoErr(t, err)
	_, other, err := s.store.createCaller("other", []string{"chat"}, s.snap)
	must.NoErr(t, err)
	// A leftover approval for a route that no longer exists must not come alive.
	must.NoErr(t, must.ErrOf(s.store.db.Exec("INSERT INTO grants(caller,route,authority) SELECT caller,'cdck-embedding',(SELECT authority FROM grants WHERE route='tei') FROM grants WHERE route='chat'")))

	if w := adminRequest(s, "PUT", "providers/tei", map[string]any{"revision": s.snap.revision, "name": "cdck-embedding"}, cookie, csrf); w.Code != 200 {
		t.Fatalf("rename: %d %s", w.Code, w.Body.String())
	}
	c, _, _, err := s.store.load()
	must.NoErr(t, err)
	p, ok := c.Providers["cdck-embedding"]
	if _, old := c.Providers["tei"]; !ok || old || p.Label != "cdck-embedding" || p.Client == nil || p.Client.Model != "m" {
		t.Fatalf("providers = %+v", c.Providers)
	}
	if r := c.Routes[0]; r.Name != "cdck-embedding" || r.Provider != "cdck-embedding" || r.LocalPrefix != "/tei/" {
		t.Fatalf("route = %+v", r)
	}
	if c.Defaults["embed"] != "cdck-embedding" {
		t.Fatalf("defaults = %v", c.Defaults)
	}
	money, err := s.store.loadMoneySettings(t.Context())
	if err != nil || len(money.Rates) != 1 || money.Rates[0].Provider != "cdck-embedding" {
		t.Fatalf("price cards = %+v, %v", money.Rates, err)
	}
	for name, tc := range map[string]struct {
		token string
		code  int
	}{"approved": {token, 200}, "other": {other, 401}} {
		r := httptest.NewRequest("POST", "/tei/embeddings", strings.NewReader("{}"))
		r.Header.Set("Authorization", "Local "+tc.token)
		w := webtest.Serve(s.ServeHTTP, r)
		if w.Code != tc.code {
			t.Errorf("%s client got %d %s, want %d", name, w.Code, w.Body.String(), tc.code)
		}
	}
	// Renaming back also works, and changes the label in the same request.
	if w := adminRequest(s, "PUT", "providers/cdck-embedding", map[string]any{"revision": s.snap.revision, "name": "tei", "label": "Qwen"}, cookie, csrf); w.Code != 200 || s.snap.config.Providers["tei"].Label != "Qwen" {
		t.Fatalf("rename back: %d %s", w.Code, w.Body.String())
	}
}

func TestRenameProviderRejections(t *testing.T) {
	s := testService(t)
	cookie, csrf := renameFixture(t, s, "http://127.0.0.1:1")
	revision := s.snap.revision
	for _, tc := range []struct{ from, to, want string }{
		{"tei", "chat", "already exists"},
		{"tei", "bad name", "letters, numbers"},
		{"tei", "ollama", "reserved"},
		{"jina", "reader", "canonical name"},
		{"missing", "new", "Unknown provider"},
	} {
		w := adminRequest(s, "PUT", "providers/"+tc.from, map[string]any{"revision": revision, "name": tc.to}, cookie, csrf)
		if w.Code < 400 || !strings.Contains(w.Body.String(), tc.want) {
			t.Errorf("%s → %s = %d %s, want %q", tc.from, tc.to, w.Code, w.Body.String(), tc.want)
		}
	}
	if s.snap.revision != revision || s.snap.config.Defaults["embed"] != "tei" {
		t.Fatalf("a rejected rename changed the configuration: %+v", s.snap.config)
	}
}
