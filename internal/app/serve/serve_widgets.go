package serve

import (
	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/widgetweb"
)

// registerWidgetRoutes preserves the ordered root authentication wrappers.
func (s *serveServer) registerWidgetRoutes(inner *http.ServeMux) {
	inner.HandleFunc("/widgets/", s.auth(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleProxy(s, w, r)
	}))
	inner.HandleFunc("/admin/widgets/reload", s.auth(s.cors(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleReload(w, r)
	})))
	inner.HandleFunc("/admin/widgets/status", s.auth(s.cors(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleStatus(w, r)
	})))
	inner.HandleFunc("/admin/widgets/stop", s.auth(s.cors(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleStop(w, r)
	})))
	inner.HandleFunc("/admin/widgets/", s.auth(s.cors(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleAction(w, r)
	})))
	inner.HandleFunc("/widgets", s.auth(func(w http.ResponseWriter, r *http.Request) {
		s.widgetEndpoints.HandleIndex(w, r)
	}))
}

func (s *serveServer) WidgetsBasePath() string { return s.cfg.basePath }

var _ widgetweb.Host = (*serveServer)(nil)
