package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/widgetweb"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/widgets"
)

func TestAdminWidgetsStopRoute(t *testing.T) {
	manager := widgets.NewManager(t.TempDir(), "/ui")
	defer manager.Close()
	srv := &serveServer{widgetEndpoints: widgetweb.Endpoints{Manager: manager}}
	mux := http.NewServeMux()
	srv.registerWidgetRoutes(mux)

	post := webtest.Serve(mux.ServeHTTP, httptest.NewRequest(http.MethodPost, "/admin/widgets/stop", nil))
	webtest.Status(t, post, http.StatusOK, "POST")
	if got := post.Body.String(); got != `{"ok":true}` {
		t.Fatalf("POST body = %q, want %q", got, `{"ok":true}`)
	}

	get := webtest.Serve(mux.ServeHTTP, httptest.NewRequest(http.MethodGet, "/admin/widgets/stop", nil))
	webtest.Status(t, get, http.StatusMethodNotAllowed, "GET")
}

func TestAdminWidgetActionRoutes(t *testing.T) {
	dir := t.TempDir()
	widgetDir := filepath.Join(dir, "example")
	must.NoErr(t, os.Mkdir(widgetDir, 0o755))
	manifest := "title: Example\ncommand: [\"echo\", \"$PORT\"]\n"
	must.NoErr(t, os.WriteFile(filepath.Join(widgetDir, "widget.yaml"), []byte(manifest), 0o644))
	manager := widgets.NewManager(dir, "/ui")
	defer manager.Close()
	srv := &serveServer{widgetEndpoints: widgetweb.Endpoints{Manager: manager}}
	mux := http.NewServeMux()
	srv.registerWidgetRoutes(mux)
	serve := func(method, path string) *httptest.ResponseRecorder {
		rec := webtest.Serve(mux.ServeHTTP, httptest.NewRequest(method, path, nil))
		return rec
	}
	state := func() string { return manager.Status()[0].State }

	for _, step := range []struct {
		path  string
		state string
	}{
		{"/admin/widgets/example/disable", "disabled"},
		{"/admin/widgets/example/disable", "disabled"},
		{"/admin/widgets/example/enable", "stopped"},
		{"/admin/widgets/example/stop", "stopped"},
	} {
		rec := serve(http.MethodPost, step.path)
		var response struct {
			widgetweb.StatusResponse
			OK bool `json:"ok"`
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &response) != nil || !response.OK {
			t.Fatalf("POST %s = %d %q, want success JSON", step.path, rec.Code, rec.Body.String())
		}
		if len(response.Widgets) != 1 || response.Widgets[0].State != step.state {
			t.Fatalf("POST %s returned widgets %+v, want %q", step.path, response.Widgets, step.state)
		}
		if got := state(); got != step.state {
			t.Fatalf("after POST %s state = %q, want %q", step.path, got, step.state)
		}
	}

	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "/admin/widgets/missing/disable", http.StatusNotFound},
		{http.MethodPost, "/admin/widgets/missing/stop", http.StatusNotFound},
		{http.MethodPost, "/admin/widgets/example/delete", http.StatusNotFound},
		{http.MethodPost, "/admin/widgets/example", http.StatusNotFound},
		{http.MethodGet, "/admin/widgets/example/disable", http.StatusMethodNotAllowed},
	} {
		if rec := serve(tc.method, tc.path); rec.Code != tc.code {
			t.Errorf("%s %s = %d %q, want %d", tc.method, tc.path, rec.Code, rec.Body.String(), tc.code)
		}
	}
	if got := state(); got != "stopped" {
		t.Errorf("state after rejected requests = %q, want stopped", got)
	}
}

func TestAdminWidgetActionsRequireAuth(t *testing.T) {
	manager := widgets.NewManager(t.TempDir(), "/ui")
	t.Cleanup(manager.Close)
	s := &serveServer{cfg: serveServerConfig{requireAuth: true, token: "secret"}, widgetEndpoints: widgetweb.Endpoints{Manager: manager}}
	mux := http.NewServeMux()
	s.registerWidgetRoutes(mux)
	for _, action := range []string{"stop", "enable", "disable"} {
		w := webtest.Serve(mux.ServeHTTP, httptest.NewRequest(http.MethodPost, "/admin/widgets/example/"+action, nil))
		if w.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s = %d, want 401", action, w.Code)
		}
	}
}
