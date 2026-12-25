package serve

import (
	"compress/gzip"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/serve/uiasset"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

// A proxied node UI must keep the node's compression for JS/CSS/JSON; the
// HTML shell is decoded, rewritten, and re-compressed for gzip clients.
func TestHubProxyPreservesNodeCompression(t *testing.T) {
	const html = `<html><head><base href="/chat/"><script>window.TERM_LLM_UI_PREFIX="/chat";</script></head><body></body></html>`
	asset := strings.Repeat("console.log('proxied asset');\n", 200)
	s := hubWithBackend(t, "/chat", func(w http.ResponseWriter, r *http.Request) {
		body, contentType := asset, "text/javascript; charset=utf-8"
		if r.URL.Path == "/chat/" {
			body, contentType = html, "text/html; charset=utf-8"
		}
		uiasset.ServeBytes(w, r, []byte(body), contentType, "public, max-age=31536000, immutable", true)
	})
	get := func(path, acceptEncoding string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if acceptEncoding != "" {
			req.Header.Set("Accept-Encoding", acceptEncoding)
		}
		rec := webtest.Serve(s.handler().ServeHTTP, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status = %d", path, rec.Code)
		}
		return rec
	}

	rec := get("/node/alpha/dist/app-abcdefgh.js", "gzip, deflate, br")
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("asset lost node compression: headers %v", rec.Header())
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" || rec.Header().Get("ETag") == "" {
		t.Fatalf("asset cache headers not passed through: %v", rec.Header())
	}
	reader, err := gzip.NewReader(rec.Body)
	must.NoErr(t, err)
	if decoded, _ := io.ReadAll(reader); string(decoded) != asset {
		t.Fatalf("asset body changed through proxy")
	}
	if rec.Body.Len() >= len(asset) {
		t.Fatalf("compressed asset (%d) not smaller than identity (%d)", rec.Body.Len(), len(asset))
	}

	rec = get("/node/alpha/", "gzip")
	if rec.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("rewritten HTML lost compression: %v", rec.Header())
	}
	compressedLen := rec.Body.Len()
	reader, err = gzip.NewReader(rec.Body)
	must.NoErr(t, err)
	decoded, err := io.ReadAll(reader)
	must.NoErr(t, err)
	reader.Close()
	got := string(decoded)
	if !strings.Contains(got, `<base href="/node/alpha/">`) || !strings.Contains(got, "window.TERM_LLM_HUB=") {
		t.Fatalf("gzip HTML was not decoded and rewritten: %q", got)
	}
	if cl := rec.Header().Get("Content-Length"); cl != fmt.Sprintf("%d", compressedLen) {
		t.Fatalf("Content-Length = %q, want %d", cl, compressedLen)
	}
	if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("missing Accept-Encoding Vary: %v", rec.Header())
	}

	rec = get("/node/alpha/dist/app-abcdefgh.js", "")
	if rec.Header().Get("Content-Encoding") != "" || rec.Body.String() != asset {
		t.Fatalf("client without gzip must receive an identity body: %v", rec.Header())
	}
}
