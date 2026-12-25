package serve

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	appserver "github.com/term-llm/term-llm/internal/app/serve/server"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/mediatype"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestHTMLMediaDelivery(t *testing.T) {
	dir := t.TempDir()
	p := &serveMediaPublisher{dir: dir}
	source := filepath.Join(t.TempDir(), "demo.htm")
	const body = `<!doctype html><html><head></head><body><button onclick="this.textContent='done'">Run</button></body></html>`
	must.NoErr(t, os.WriteFile(source, []byte(body), 0600))
	stored, err := p.PublishMedia(context.Background(), source, "text/html")
	must.NoErr(t, err)
	s := &serveServer{cfg: serveServerConfig{basePath: "/chat", filesDir: dir, requireAuth: true, token: "tkn-123", ui: true}, cfgRef: &config.Config{}, mediaPublisher: p}
	s.cfgRef.Image.OutputDir = dir
	entries := s.toolMediaEntries([]core.MediaArtifact{{Reference: "ref", StoredPath: stored, MediaType: "text/html"}})
	if len(entries) != 1 || entries[0].URL != "/chat/media/"+filepath.Base(stored) {
		t.Fatalf("entries: %+v", entries)
	}
	mux := s.httpHandler()
	url := entries[0].URL
	for _, tc := range []struct {
		method, dest, rng string
		auth              bool
		status            int
	}{{"GET", "document", "", false, 401}, {"HEAD", "document", "", true, 200}, {"GET", "iframe", "", true, 200}, {"GET", "document", "", true, 200}, {"GET", "document", "bytes=0-14", true, 206}} {
		req := httptest.NewRequest(tc.method, url, nil)
		req.Header.Set("Sec-Fetch-Dest", tc.dest)
		req.Header.Set("Range", tc.rng)
		if tc.auth {
			req.Header.Set("Authorization", "Bearer tkn-123")
		}
		rec := webtest.Serve(mux.ServeHTTP, req)
		if rec.Code != tc.status {
			t.Fatalf("%+v: %d: %s", tc, rec.Code, rec.Body.String())
		}
		if !tc.auth {
			continue
		}
		if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" || rec.Header().Get("X-Content-Type-Options") != "nosniff" || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("headers: %v", rec.Header())
		}
		csp := "; " + rec.Header().Get("Content-Security-Policy") + ";"
		for _, directive := range []string{"sandbox allow-scripts", "default-src 'none'", "script-src 'unsafe-inline'", "base-uri 'none'", "form-action 'none'", "frame-ancestors 'self'", "frame-src 'none'", "connect-src 'none'", "worker-src 'none'"} {
			if !strings.Contains(csp, "; "+directive+";") {
				t.Fatalf("missing or broadened %s: %s", directive, csp)
			}
		}
		if tc.method == "GET" && tc.rng == "" && rec.Body.String() != body {
			t.Fatal("published document changed")
		}
	}
	script, err := os.ReadFile("server/preview_snapshot.js")
	must.NoErr(t, err)
	preview := body + "<script>" + string(script) + "</script>"
	request := func(method, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer tkn-123")
		if path == url+"?preview=1" {
			req.Header.Set("If-Modified-Since", "Fri, 31 Dec 9999 23:59:59 GMT")
			req.Header.Set("Range", "bytes=0-14")
		}
		rec := webtest.Serve(mux.ServeHTTP, req)
		return rec
	}
	webtest.Status(t, mediaDownloadRequest(mux, "GET", url+"?preview=1", false, ""), 401, "unauthorized preview")
	for _, method := range []string{"GET", "HEAD"} {
		rec := request(method, url+"?preview=1")
		h := rec.Header()
		if rec.Code != 200 || h.Get("Content-Length") != strconv.Itoa(len(preview)) || h.Get("Last-Modified") != "" ||
			h.Get("Content-Type") != "text/html; charset=utf-8" || h.Get("Cache-Control") != "private, no-store" ||
			h.Get("Content-Security-Policy") != appserver.InteractiveHTMLCSP {
			t.Fatalf("%s preview: %d %v", method, rec.Code, h)
		}
		if method == "GET" && rec.Body.String() != preview || method == "HEAD" && rec.Body.Len() != 0 {
			t.Fatalf("%s: unexpected preview body (%d bytes)", method, rec.Body.Len())
		}
	}
	assertHTMLZip(t, request("GET", url+"?preview=1&download=zip").Body.Bytes(), body)
	for _, query := range []string{"?preview=1&download=", "?preview=0", "?preview=1&preview=0"} {
		if rec := request("GET", url+query); rec.Code != 200 || rec.Body.String() != body {
			t.Fatalf("%s: published document changed", query)
		}
	}
	textName := strings.TrimSuffix(filepath.Base(stored), ".html") + ".txt"
	must.NoErr(t, os.WriteFile(filepath.Join(dir, textName), []byte(body), 0600))
	if rec := request("GET", "/chat/media/"+textName+"?preview=1"); rec.Code != 200 || rec.Body.String() != body || rec.Header().Get("Content-Security-Policy") != passiveFileCSP {
		t.Fatalf("preview altered plain text: %d %v", rec.Code, rec.Header())
	}
	for _, prefix := range []string{"files", "images"} {
		req := httptest.NewRequest("GET", "/chat/"+prefix+"/"+filepath.Base(stored), nil)
		req.Header.Set("Authorization", "Bearer tkn-123")
		rec := webtest.Serve(mux.ServeHTTP, req)
		if rec.Code != 200 || rec.Header().Get("Content-Security-Policy") != passiveFileCSP || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("alternate %s: %d %v", prefix, rec.Code, rec.Header())
		}
	}
	hub := hubWithBackend(t, "/chat", mux.ServeHTTP)
	rec := webtest.Serve(hub.handler().ServeHTTP, httptest.NewRequest("GET", "/node/alpha"+strings.TrimPrefix(url, "/chat"), nil))
	if rec.Code != 200 || rec.Body.String() != body || rec.Header().Get("Content-Security-Policy") != appserver.InteractiveHTMLCSP {
		t.Fatalf("Hub rewrote artifact: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}
	rec = webtest.Serve(hub.handler().ServeHTTP, httptest.NewRequest("GET", "/node/alpha"+strings.TrimPrefix(url, "/chat")+"?preview=1", nil))
	if rec.Code != 200 || rec.Body.String() != preview || rec.Header().Get("Content-Security-Policy") != appserver.InteractiveHTMLCSP || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("Hub altered preview: %d %v", rec.Code, rec.Header())
	}
	for _, prefix := range []string{"files", "images"} {
		rec := webtest.Serve(hub.handler().ServeHTTP, httptest.NewRequest("GET", "/node/alpha/"+prefix+"/"+filepath.Base(stored), nil))
		if rec.Code != 200 || rec.Header().Get("Content-Disposition") != "" || rec.Header().Get("Content-Security-Policy") != passiveFileCSP || rec.Body.String() != body {
			t.Fatalf("Hub altered passive %s document: %d %v %s", prefix, rec.Code, rec.Header(), rec.Body.String())
		}
	}
	for _, path := range []string{"/chat/", "/node/alpha/"} {
		handler := mux
		if path == "/node/alpha/" {
			handler = hub.handler()
		}
		rec := webtest.Serve(handler.ServeHTTP, httptest.NewRequest("GET", path, nil))
		if rec.Code != 200 || rec.Header().Get("Content-Security-Policy") != "frame-src 'self'" || !strings.Contains(rec.Body.String(), "TERM_LLM_UI_PREFIX") {
			t.Fatalf("chat shell %s: %d %v", path, rec.Code, rec.Header())
		}
		if path == "/node/alpha/" && !strings.Contains(rec.Body.String(), "window.TERM_LLM_HUB=") {
			t.Fatal("Hub did not inject trusted shell bootstrap")
		}
	}
	for _, size := range []int64{0, mediatype.HTMLFormat().MaxBytes + 1} {
		must.NoErr(t, os.Truncate(stored, size))
		rec := request("GET", url+"?preview=1")
		if rec.Code != 404 {
			t.Fatalf("preview size %d: status %d", size, rec.Code)
		}
	}
}

func TestHTMLPublisherRejectsInvalidCopy(t *testing.T) {
	p := &serveMediaPublisher{dir: t.TempDir()}
	source := filepath.Join(t.TempDir(), "invalid.html")
	for _, data := range [][]byte{nil, {0xff}, {'a', 0}, make([]byte, (4<<20)+1)} {
		must.NoErr(t, os.WriteFile(source, data, 0600))
		if _, err := p.PublishMedia(context.Background(), source, "text/html"); err == nil {
			t.Fatal("invalid copy accepted")
		}
	}
	files, err := os.ReadDir(p.dir)
	if err != nil || len(files) != 0 {
		t.Fatalf("files after rejection: %v, %v", files, err)
	}
}

func TestHTMLMediaStoreIsolation(t *testing.T) {
	dir := t.TempDir()
	s := &serveServer{mediaPublisher: &serveMediaPublisher{dir: dir}}
	hash := strings.Repeat("a", 32)
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		must.NoErr(t, os.MkdirAll(filepath.Dir(path), 0700))
		must.NoErr(t, os.WriteFile(path, []byte("<!doctype html><title>Demo</title>"), 0600))
		return path
	}
	stored := write(hash + ".html")
	for _, name := range []string{"demo.html", hash + ".htm", strings.ToUpper(hash) + ".html", "nested/" + hash + ".html"} {
		write(name)
		rec := webtest.Serve(s.handleMedia, httptest.NewRequest("GET", "/media/"+name, nil))
		if rec.Code != 404 || s.mediaURL(filepath.Join(dir, name)) != "" {
			t.Errorf("noncanonical %s: %d", name, rec.Code)
		}
	}
	link := strings.Repeat("b", 32) + ".html"
	must.NoErr(t, os.Symlink(stored, filepath.Join(dir, link)))
	rec := webtest.Serve(s.handleMedia, httptest.NewRequest("GET", "/media/"+link, nil))
	if rec.Code != 404 || s.mediaURL(filepath.Join(dir, link)) != "" {
		t.Errorf("store symlink accepted: %d", rec.Code)
	}
	for _, artifact := range []core.MediaArtifact{{StoredPath: stored, MediaType: "image/png"}, {StoredPath: write("fixture.png"), MediaType: "text/html"}} {
		if entries := s.toolMediaEntries([]core.MediaArtifact{artifact}); len(entries) != 0 {
			t.Errorf("projected mismatched artifact: %+v", entries)
		}
	}
}
