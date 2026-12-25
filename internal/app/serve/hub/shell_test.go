package hub

import (
	"encoding/xml"
	"net/url"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDashboardFaviconTerminalGrid(t *testing.T) {
	shell := RenderShell(ShellView{Dashboard: true})
	_, after, ok := strings.Cut(shell, `<link rel="icon" href="data:image/svg+xml,`)
	if !ok {
		t.Fatal("dashboard missing inline SVG favicon")
	}
	encoded, _, ok := strings.Cut(after, `"`)
	if !ok {
		t.Fatal("unterminated favicon URL")
	}
	svg, err := url.PathUnescape(encoded)
	must.NoErr(t, err, "decode favicon")
	var root struct{ XMLName xml.Name }
	must.NoErr(t, xml.Unmarshal([]byte(svg), &root), "parse favicon SVG")
	if root.XMLName.Local != "svg" {
		t.Fatalf("favicon root = %q, want svg", root.XMLName.Local)
	}
	for _, fragment := range []string{
		`viewBox='0 0 64 64'`,
		`width='64' height='64' rx='14' fill='#16634e'`,
		`d='m16 20 12 12-12 12'`,
		`x='37' y='29' width='6' height='6' rx='1.3'`,
		`x='37' y='39' width='6' height='6' rx='1.3'`,
		`x='47' y='29' width='6' height='6' rx='1.3'`,
		`x='47' y='39' width='6' height='6' rx='1.3'`,
	} {
		if !strings.Contains(svg, fragment) {
			t.Errorf("dashboard favicon missing %q", fragment)
		}
	}
}

func TestNonDashboardShellOmitsDashboardFavicon(t *testing.T) {
	if strings.Contains(RenderShell(ShellView{}), `rel="icon"`) {
		t.Fatal("non-dashboard shell unexpectedly includes dashboard favicon")
	}
}
