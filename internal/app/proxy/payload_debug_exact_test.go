package proxy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestPayloadDebugExactRequestLookup(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	lookup := func(id string) *httptest.ResponseRecorder {
		return adminRequest(s, "GET", "debug/captures/"+id, nil, cookie, csrf)
	}
	webtest.Status(t, lookup("px_missing"), 404)
	if _, err := os.Stat(s.payloadDebugDirectory()); !os.IsNotExist(err) {
		t.Fatal("lookup created archive", err)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "PRIVATE-RESPONSE")
	}))
	defer up.Close()
	webtest.Status(t, adminRequest(s, "PUT", "secrets", map[string]string{"name": "key", "value": "PRIVATE-HEADER"}, cookie, csrf), 200)
	configure(t, s, Config{Routes: []Route{route("r", "/r/", up.URL, "X-Local", "key")}}, map[string]material{"key": boundMaterial(t, up.URL, "PRIVATE-HEADER")})
	token := caller(t, s, "r")
	send := func() string {
		out := call(s, "POST", "/r/anything?value=PRIVATE-QUERY", "X-Local", token, strings.NewReader("PRIVATE-REQUEST"))
		webtest.Status(t, out, 200)
		return out.Header().Get("X-Term-LLM-Proxy-Request-ID")
	}
	enableDebugAdmin(t, s, cookie, csrf)
	id := send()
	for i := range 51 {
		rec, req := debugRequest(fmt.Sprintf("px_new_%02d", i))
		rec.Started = 1<<62 + int64(i)
		s.beginPayloadCapture(rec, req).finish(rec)
	}
	if out := adminRequest(s, "GET", "debug/captures", nil, cookie, csrf); out.Code != 200 || strings.Contains(out.Body.String(), id) {
		t.Fatal("fixture must fall outside default list window", out.Code, out.Body.String())
	}
	must.NoErr(t, s.setPayloadDebugEnabled(false))
	uncaptured := send()
	webtest.Status(t, lookup(uncaptured), 404)
	assertExact := func() {
		t.Helper()
		out := lookup(id)
		var info struct {
			ID       string
			Finished bool
			Files    []string
			Streams  map[string]capturedStream
		}
		if err := json.Unmarshal(out.Body.Bytes(), &info); err != nil || out.Code != 200 || info.ID != id || !info.Finished ||
			strings.Join(info.Files, ",") != "request.body,response.body,request.headers,upstream-request.headers,upstream-response.headers" {
			t.Fatal(out.Code, out.Body.String(), err)
		}
		if body := info.Streams["response.body"]; body.BytesSeen != int64(len("PRIVATE-RESPONSE")) || body.BytesStored != body.BytesSeen || body.Truncated {
			t.Fatalf("response capture stats = %+v", body)
		}
		if out.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("metadata cacheable", out.Header())
		}
		preview := lookup(id + "/request.body?limit=7")
		if preview.Code != 200 || !strings.Contains(preview.Body.String(), `"content":"PRIVATE"`) || preview.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(preview.Code, preview.Body.String())
		}
		ledger := adminRequest(s, "GET", "requests?id="+id, nil, cookie, csrf)
		var page struct{ Requests []Record }
		if err := json.Unmarshal(ledger.Body.Bytes(), &page); err != nil || len(page.Requests) != 1 || page.Requests[0].ID != id || strings.Contains(ledger.Body.String(), "PRIVATE-") {
			t.Fatal(ledger.Code, ledger.Body.String(), err)
		}
	}
	assertExact()
	must.NoErr(t, s.Close())
	s, err := Open(s.opts)
	must.NoErr(t, err)
	defer s.Close()
	cookie, csrf = loginAdmin(t, s)
	// An unrelated non-record entry would fail a capture listing. Exact
	// reads inspect only this record, even on the first request after restart.
	must.NoErr(t, os.WriteFile(filepath.Join(s.payloadDebugDirectory(), "unrelated"), nil, 0600))
	assertExact()
	if s.payloadDebug != nil {
		t.Fatal("exact reads initialized capture")
	}
}

func TestPayloadDebugExactRequestLookupEdgeCases(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	enableDebugAdmin(t, s, cookie, csrf)
	const id = "px_exact"
	rec, req := debugRequest(id)
	capture := s.beginPayloadCapture(rec, req)
	expect := func(path string, code int, body string) {
		t.Helper()
		out := adminRequest(s, "GET", "debug/captures/"+path, nil, cookie, csrf)
		if out.Code != code || !strings.Contains(out.Body.String(), body) {
			t.Fatal(out.Code, out.Body.String())
		}
	}
	expect("", 400, "Invalid capture ID")
	expect("%2e%2e", 400, "Invalid capture ID")
	expect("px_other", 404, "not found")
	expect(id, 200, `"files":[],"finished":false`)
	capture.observe("response.body", []byte("private"), false, false, false)
	expect(id, 200, `"files":["response.body"],"finished":false`)
	capture.finish(rec)
	must.NoErr(t, os.Truncate(filepath.Join(capture.dir, "response.body"), 0))
	expect(id, 200, `"files":[],"finished":true`)
	manifest := filepath.Join(capture.dir, "manifest.json")
	must.NoErr(t, os.WriteFile(manifest, []byte(`{"id":"px_wrong"}`), 0600))
	expect(id, 404, "not found")
	expect(id+"/response.body", 404, "not found")
	must.NoErr(t, os.RemoveAll(capture.dir))
	expect(id, 404, "not found")
}
