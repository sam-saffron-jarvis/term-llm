package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/hubhost"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestServeHealthIdentityGating(t *testing.T) {
	srv := &serveServer{cfg: serveServerConfig{
		requireAuth: true,
		token:       "node-token",
		agentName:   "jarvis",
		ui:          true,
	}}

	// Unauthenticated: bare status only.
	rec := webtest.Serve(srv.handleHealth, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	webtest.Status(t, rec, http.StatusOK)
	if strings.Contains(rec.Body.String(), "jarvis") {
		t.Errorf("unauthenticated healthz leaked identity: %s", rec.Body.String())
	}

	// With the bearer token: identity fields included.
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Authorization", "Bearer node-token")
	rec = webtest.Serve(srv.handleHealth, req)
	var resp struct {
		Status       string   `json:"status"`
		Agent        string   `json:"agent"`
		Version      string   `json:"version"`
		Capabilities []string `json:"capabilities"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &resp))
	if resp.Agent != "jarvis" || resp.Version == "" || len(resp.Capabilities) == 0 {
		t.Errorf("authed healthz = %+v, want identity fields", resp)
	}

	// Wrong token: no identity.
	req = httptest.NewRequest(http.MethodGet, "/healthz", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec = webtest.Serve(srv.handleHealth, req)
	if strings.Contains(rec.Body.String(), "jarvis") {
		t.Errorf("wrong-token healthz leaked identity: %s", rec.Body.String())
	}
}

func TestServeWebHubFlagsInjectContext(t *testing.T) {
	srv := &serveServer{cfg: serveServerConfig{
		basePath:    "/chat",
		hubURL:      "http://127.0.0.1:8090/",
		hubNodeID:   "jarvis",
		hubNodeName: "Jarvis",
	}}
	html := string(srv.buildIndexHTML(""))
	if !strings.Contains(html, `window.TERM_LLM_HUB={"nodeId":"jarvis","nodeName":"Jarvis","url":"http://127.0.0.1:8090/"}`) {
		t.Errorf("index missing hub context: %s", html[:min(600, len(html))])
	}
}

// Guard against the serveui shapes drifting away from the hub's rebase
// needles (see hubRebaseUIPrefix).
func TestHubRebaseNeedlesMatchServeOutput(t *testing.T) {
	srv := &serveServer{cfg: serveServerConfig{basePath: "/chat"}}
	html := srv.buildIndexHTML("")
	rewritten, baseHits, prefixHits := hubhost.RebaseUIPrefix(html, "/chat", "/node/x")
	if baseHits == 0 || prefixHits == 0 {
		t.Fatalf("rebase needles drifted: baseHits=%d prefixHits=%d", baseHits, prefixHits)
	}
	if !strings.Contains(string(rewritten), `<base href="/node/x/">`) {
		t.Error("rebased html missing new base tag")
	}
	if !strings.Contains(string(rewritten), `type="module" src="`+uiBuildAsset(t, "dist/app.js")+`"`) || strings.Contains(string(rewritten), `src="dist/app.js?v=`) {
		t.Error("rebased html lost canonical relative Preact module URL")
	}
	moduleURL, err := url.Parse("https://hub.example/node/x/" + uiBuildAsset(t, "dist/app.js"))
	must.NoErr(t, err)
	lazyURL, err := moduleURL.Parse("./" + strings.TrimPrefix(uiBuildAsset(t, "dist/chunks/katex.js"), "dist/"))
	must.NoErr(t, err)
	if got, want := lazyURL.Path, "/node/x/"+uiBuildAsset(t, "dist/chunks/katex.js"); got != want {
		t.Fatalf("Hub lazy chunk path = %q, want %q", got, want)
	}
}
