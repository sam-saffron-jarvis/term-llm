package widgetweb

import (
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/widgets"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWidgetIndexUsesProxyPortableLinks(t *testing.T) {
	dir := t.TempDir()
	widgetDir := filepath.Join(dir, "example")
	must.NoErr(t, os.Mkdir(widgetDir, 0o755))
	manifest := "title: Example\nmount: example\ncommand: [\"echo\", \"$PORT\"]\n"
	must.NoErr(t, os.WriteFile(filepath.Join(widgetDir, "widget.yaml"), []byte(manifest), 0o644))
	manager := widgets.NewManager(dir, "/ui")
	defer manager.Close()
	srv := &Endpoints{Manager: manager}

	rec := webtest.Serve(srv.HandleIndex, httptest.NewRequest(http.MethodGet, "/widgets", nil))
	webtest.Status(t, rec, http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, `href="widgets/example/"`) {
		t.Fatalf("index missing relative widget link: %s", body)
	}
	if strings.Contains(body, `href="/ui/widgets/example/"`) {
		t.Fatalf("index baked in node-local base path: %s", body)
	}
	must.NoErr(t, manager.SetDisabled("example", true))
	rec = webtest.Serve(srv.HandleIndex, httptest.NewRequest(http.MethodGet, "/widgets", nil))
	body = rec.Body.String()
	if !strings.Contains(body, "<td>disabled</td>") || strings.Contains(body, `href="widgets/example/"`) {
		t.Fatalf("disabled widget should be listed without a launch link: %s", body)
	}
}
