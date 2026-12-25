package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func modelRoute(upstream, model string) Route {
	r := route("typesafe", "/typesafe/", upstream, "X-Local", "key")
	r.Provider, r.Profile, r.Model = "typesafe", "typesafe", model
	return r
}

func TestRouteModelReplacesOrFillsInTheClientModel(t *testing.T) {
	var body string
	var length int64
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		data, _ := io.ReadAll(r.Body)
		body, length = string(data), r.ContentLength
		_, _ = io.WriteString(w, `{}`)
	}))
	defer up.Close()
	send := func(s *Service, r Route, token, path, contentType, encoding, body string) int {
		req := httptest.NewRequest(http.MethodPost, "/typesafe"+path, strings.NewReader(body))
		req.Header.Set(r.CallerAuth.Header, r.CallerAuth.Prefix+token)
		req.Header.Set("Content-Type", contentType)
		if encoding != "" {
			req.Header.Set("Content-Encoding", encoding)
		}
		w := webtest.Serve(s.ServeHTTP, req)
		return w.Code
	}

	s := testService(t)
	r := modelRoute(up.URL, "jev-1.16.0")
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "upstream-key"}})
	token := caller(t, s, r.Name)
	for _, tc := range []struct{ name, path, contentType, encoding, in, want string }{
		{"override", "/v1/systemone", "application/json", "", `{"state":"x","model":"jev-latest"}`, `{"state":"x","model":"jev-1.16.0"}`},
		{"omitted", "/v1/systemone", "application/json; charset=utf-8", "identity", `{"state":"x"}`, `{"model":"jev-1.16.0","state":"x"}`},
		{"other endpoint untouched", "/v1/other", "application/json", "", `{"model":"jev-latest"}`, `{"model":"jev-latest"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if code := send(s, r, token, tc.path, tc.contentType, tc.encoding, tc.in); code != 200 || body != tc.want || length != int64(len(tc.want)) {
				t.Fatalf("status %d, upstream got %q (length %d), want %q", code, body, length, tc.want)
			}
		})
	}

	// A body the proxy cannot edit must not reach the upstream with another model.
	before := calls.Load()
	for _, tc := range []struct {
		contentType, encoding, in string
		want                      int
	}{
		{"application/json", "", `not json`, 400},
		{"application/json", "", `{"model":"a","model":"b"}`, 400},
		{"application/json", "gzip", `{}`, 415},
		{"text/plain", "", `{}`, 415},
	} {
		if code := send(s, r, token, "/v1/systemone", tc.contentType, tc.encoding, tc.in); code != tc.want {
			t.Errorf("%s %s %q: got %d, want %d", tc.contentType, tc.encoding, tc.in, code, tc.want)
		}
	}
	s.opts.MaxBody = 64
	req := httptest.NewRequest(http.MethodPost, "/typesafe/v1/systemone", io.MultiReader(strings.NewReader(`{"state":"`+strings.Repeat("x", 100)+`"}`)))
	req.ContentLength = -1
	req.Header.Set(r.CallerAuth.Header, r.CallerAuth.Prefix+token)
	req.Header.Set("Content-Type", "application/json")
	w := webtest.Serve(s.ServeHTTP, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized chunked body: got %d", w.Code)
	}
	if calls.Load() != before {
		t.Fatal("a refused request reached the upstream")
	}
	records, _, err := s.store.records(nil, 10)
	if err != nil || records[0].Outcome != "denied" || records[0].Money == nil || records[0].Money.Kind != "no_charge_expected" {
		t.Fatalf("refusal record: %+v (%v)", records, err)
	}
}

func TestRouteModelChangeKeepsClientApproval(t *testing.T) {
	var body string
	up := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		body = string(data)
	}))
	defer up.Close()
	s := testService(t)
	r := modelRoute(up.URL, "")
	configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "upstream-key"}})
	token := caller(t, s, r.Name)
	for _, tc := range []struct{ model, want string }{
		{"", `{"model":"mine"}`},
		{"jev-1.16.0", `{"model":"jev-1.16.0"}`},
	} {
		r.Model = tc.model
		configure(t, s, Config{Routes: []Route{r}}, map[string]material{"key": {Value: "upstream-key"}})
		req := httptest.NewRequest(http.MethodPost, "/typesafe/v1/systemone", strings.NewReader(`{"model":"mine"}`))
		req.Header.Set(r.CallerAuth.Header, r.CallerAuth.Prefix+token)
		req.Header.Set("Content-Type", "application/json")
		w := webtest.Serve(s.ServeHTTP, req)
		if w.Code != 200 || body != tc.want {
			t.Fatalf("model %q: status %d, upstream got %q", tc.model, w.Code, body)
		}
	}
}

func TestRouteModelValidation(t *testing.T) {
	for _, tc := range []struct {
		profile, model string
		ok             bool
	}{
		{"typesafe", "jev-1.16.0", true},
		{"openai-decisions", "gpt-5.5", true},
		{"cloudflare-clef", "clef", false}, // The model is part of the path.
		{"openai", "gpt-5.5", false},
		{"", "jev-1.16.0", false},
		{"typesafe", "jev 1.16", false},
		{"typesafe", "jev\n", false},
		{"typesafe", strings.Repeat("x", 129), false},
	} {
		r := Route{Profile: tc.profile, Model: tc.model}
		if err := validatePolicy(&r); (err == nil) != tc.ok {
			t.Errorf("%s %q: %v", tc.profile, tc.model, err)
		}
	}
}
