package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/debugheaders"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestDebugHiddenHeadersAPI(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	defaults := debugheaders.DefaultNamePatterns()
	active := func() []string {
		t.Helper()
		out := adminRequest(s, "GET", "debug", nil, cookie, csrf)
		var status payloadDebugStatus
		if err := json.Unmarshal(out.Body.Bytes(), &status); err != nil || out.Code != 200 || status.HiddenHeaders == nil {
			t.Fatalf("status: %d %s %v", out.Code, out.Body, err)
		}
		if !slices.Equal(status.DefaultHiddenHeaders, defaults) {
			t.Fatalf("defaults = %v", status.DefaultHiddenHeaders)
		}
		return status.HiddenHeaders
	}
	save := func(body any) *httptest.ResponseRecorder {
		t.Helper()
		return adminRequest(s, "POST", "debug", body, cookie, csrf)
	}
	if got := active(); !slices.Equal(got, defaults) {
		t.Fatalf("initial patterns = %v", got)
	}
	edited := []string{"auth", "^x-employee"}
	webtest.Status(t, save(map[string]any{"hidden_headers": []string{" auth ", "", "^x-employee"}}), 200)
	if got := active(); !slices.Equal(got, edited) {
		t.Fatalf("saved patterns = %v", got)
	}
	for name, body := range map[string]any{
		"null":          map[string]any{"hidden_headers": nil},
		"missing":       map[string]any{},
		"with toggle":   map[string]any{"hidden_headers": []string{}, "enabled": false},
		"unknown field": map[string]any{"hidden_headers": edited, "extra": true},
		"bad regex":     map[string]any{"hidden_headers": []string{"auth("}},
	} {
		if out := save(body); out.Code != 400 {
			t.Errorf("%s: %d %s", name, out.Code, out.Body)
		}
	}
	if out := adminRequest(s, "POST", "debug", map[string]any{"hidden_headers": []string{}}, cookie, ""); out.Code != 403 {
		t.Errorf("missing CSRF: %d", out.Code)
	}
	if got := active(); !slices.Equal(got, edited) {
		t.Fatalf("rejected edits changed patterns: %v", got)
	}
}

func TestDebugHiddenHeadersApplyToNextCapture(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer up.Close()
	r := openCodeGoPreset(t).NewRoute("opencode-go", "opencode-go", "")
	r.AllowHTTP = true
	for i := range r.Rules {
		r.Rules[i].Upstream = up.URL
	}
	configure(t, s, Config{Routes: []Route{r}}, nil)
	enableDebugAdmin(t, s, cookie, csrf)
	token := caller(t, s, r.Name)
	captured := func() debugheaders.Summary {
		t.Helper()
		req := httptest.NewRequest("POST", "/opencode-go/chat/completions", strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Anthropic-Beta", "one,two")
		req.Header.Set("X-Employee", "sam")
		out := webtest.Serve(s.ServeHTTP, req)
		id := out.Header().Get("X-Term-LLM-Proxy-Request-ID")
		file := adminRequest(s, "GET", "debug/captures/"+id+"/"+debugheaders.Request, nil, cookie, csrf)
		var preview struct{ Content string }
		var summary debugheaders.Summary
		if err := json.Unmarshal(file.Body.Bytes(), &preview); err != nil {
			t.Fatal(out.Code, file.Code, err)
		}
		must.NoErr(t, json.Unmarshal([]byte(preview.Content), &summary))
		return summary
	}
	first := captured()
	if debugTestHeader(first, "X-Employee").Value != "sam" || debugTestHeader(first, "Anthropic-Beta").Value != "one,two" {
		t.Fatalf("default capture = %+v", first)
	}
	webtest.Status(t, adminRequest(s, "POST", "debug", map[string]any{"hidden_headers": []string{"employee"}}, cookie, csrf), 200)
	second := captured()
	if debugTestHeader(second, "X-Employee").Value != "[redacted]" || debugTestHeader(second, "Authorization").Value != "Bearer "+token[:3]+"…" {
		t.Fatalf("edited capture = %+v", second)
	}
}
