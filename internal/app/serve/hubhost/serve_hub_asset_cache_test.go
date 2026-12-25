package hubhost

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/serveui"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestHubJSVersionedCacheScope(t *testing.T) {
	s := hubWithBackend(t, "/chat", func(http.ResponseWriter, *http.Request) {})
	handler := s.handler()
	shell := webtest.Serve(handler.ServeHTTP, httptest.NewRequest(http.MethodGet, "/", nil))
	version := serveui.HubAssetVersion()
	if !strings.Contains(shell.Body.String(), `src="/dist/hub.js?v=`+version+`"`) {
		t.Fatal("shell missing versioned Hub JS")
	}
	for _, query := range []string{"", "?v=wrong", "?v=" + version} {
		recorder := webtest.Serve(handler.ServeHTTP, httptest.NewRequest(http.MethodGet, "/dist/hub.js"+query, nil))
		want := "no-cache"
		if query == "?v="+version {
			want = "public, max-age=31536000, immutable"
		}
		if recorder.Code != 200 || recorder.Header().Get("Cache-Control") != want {
			t.Fatalf("query %s status/cache=%d/%s", query, recorder.Code, recorder.Header().Get("Cache-Control"))
		}
	}
}
