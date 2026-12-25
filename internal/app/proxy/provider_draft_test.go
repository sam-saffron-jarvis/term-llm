package proxy

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/providercheck"
	"github.com/term-llm/term-llm/internal/app/proxy/providerhealth"
	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestProviderDraftBeforeCreateAndEdit(t *testing.T) {
	s := testService(t)
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1/models" || r.Method != "GET" {
			t.Errorf("unexpected operation %s %s", r.Method, r.URL)
			w.WriteHeader(404)
			return
		}
		if r.Header.Get("Authorization") != "Bearer draft-credential" {
			w.WriteHeader(401)
			io.WriteString(w, "private error")
			return
		}
		io.WriteString(w, `{"data":[{"id":"draft-credential"},{"id":"sample"}]}`)
	}))
	defer up.Close()
	cookie, csrf := loginAdmin(t, s)
	base := s.snap
	in := providerCreateInput{Name: "demo", Preset: "openai", Value: "bad-key", Routes: []providerplan.RouteInput{{Name: "demo", Upstream: up.URL + "/v1", AllowHTTP: true}}}
	check := func(revision int64, draft providerplan.Draft, token string, want int) providercheck.Result {
		t.Helper()
		w := adminRequest(s, "POST", "provider-test", map[string]any{"revision": revision, "draft": draft}, cookie, token)
		if strings.Contains(w.Body.String(), "draft-credential") || strings.Contains(w.Body.String(), "private error") {
			t.Fatal("draft response leaked upstream content")
		}
		webtest.Status(t, w, want)
		if want == 200 {
			return proxyResponse[providercheck.Result](t, w, want)
		}
		return providercheck.Result{}
	}
	d := providerplan.Draft{Create: &in}
	check(base.revision, d, "", 403)
	check(base.revision+1, d, csrf, 409)
	if got := check(base.revision, d, csrf, 200); got.OK || got.Status != 401 {
		t.Fatalf("rejected key: %+v", got)
	}
	in.Value = "draft-credential"
	if got := check(base.revision, d, csrf, 200); !got.OK || got.Models != 2 {
		t.Fatalf("corrected draft: %+v", got)
	}
	if s.snap != base || len(s.snap.config.Routes) != 0 || proxyCount(t, s.store, "SELECT count(*) FROM secrets") != 0 || calls.Load() != 2 {
		t.Fatal("draft was published or request count incorrect")
	}
	in.Revision = base.revision
	if w := adminRequest(s, "POST", "providers", in, cookie, csrf); w.Code != 201 || calls.Load() != 2 {
		t.Fatalf("creation sent another request or failed: %d %s", w.Code, w.Body)
	}
	if providers, _ := adminProviderMap(t, s); providers["demo"].Status != "green" || providers["demo"].LastSuccessSource != "test" {
		t.Fatalf("unchanged tested settings did not stay verified: %+v", providers["demo"])
	}
	saved := s.snap
	edit := saved.config.Routes[0]
	if got := check(saved.revision, providerplan.Draft{Route: &edit, Replace: "demo", Value: "wrong", Secret: "demo"}, csrf, 200); got.Status != 401 {
		t.Fatalf("did not use unsaved key: %+v", got)
	}
	if s.snap != saved || !providerCheck(t, s, "demo", 200).OK || calls.Load() != 4 {
		t.Fatal("editing affected saved key")
	}
}

func TestProviderRelayCheck(t *testing.T) {
	s := testService(t)
	var calls atomic.Int32
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Method != "GET" || r.Header.Get("Api-Key") != "synthetic-upstream-secret" || r.Header.Get("Api-Username") != "alice" || r.Header.Get("Cookie") != "" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected auth in test GET")
		}
		switch r.URL.RequestURI() {
		case "/api/t/123?sort=date":
			w.WriteHeader(204)
		case "/api/t/redir":
			http.Redirect(w, r, "/api/t/secret", 302)
		default:
			t.Errorf("unexpected URL %v", r.URL)
		}
	})
	c := relayConfig(up.URL+"/api", "Api-Username")
	c.Routes[0].RateLimitPerMinute = new(2)
	configure(t, s, c, relaySecrets)
	client := relayClient(t, s, "Alice", "alice").Caller.ID
	cookie, csrf := loginAdmin(t, s)
	check := func(path, who string) providercheck.Result {
		t.Helper()
		w := adminRequest(s, "POST", "providers/relay-api/test", map[string]string{"path": path, "client_id": who}, cookie, csrf)
		return proxyResponse[providercheck.Result](t, w, 200)
	}
	for _, p := range []string{"https://example.test/t/123", "//example.test/t/123", "/t/%252e%252e/x", "/t/123?api_key=foo", "/t/123#ignored", "/no"} {
		if got := check(p, client); got.OK || got.Status != 0 {
			t.Errorf("%s was sent: %+v", p, got)
		}
	}
	if check("/t/123", "").OK || check("/t/123", "missing").OK || calls.Load() != 0 {
		t.Fatal("missing grant dispatched")
	}
	if got := check("/t/123?sort=date", client); !got.OK || got.Status != 204 {
		t.Fatalf("GET failed: %+v", got)
	}
	if got := check("/t/redir", client); got.OK || got.Status != 302 {
		t.Fatalf("redirect followed: %+v", got)
	}
	if providers, _ := adminProviderMap(t, s); providers["relay-api"].Status != "green" || providers["relay-api"].LastTestOK == nil || *providers["relay-api"].LastTestOK {
		t.Fatalf("redirect on chosen path should not invalidate the prior success: %+v", providers["relay-api"])
	}
	if got := check("/t/123", client); got.OK || !strings.Contains(got.Message, "limit") || calls.Load() != 2 {
		t.Fatalf("limit bypassed: %+v", got)
	}
}

func TestProviderRelayDraftHeaders(t *testing.T) {
	s := testService(t)
	up := relayUpstream(t, s, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Api-Username") != "example" || r.Header.Get("Api-Key") != "draft-key" || r.URL.Path != "/t/123" {
			t.Error("wrong draft destination or headers")
		}
		fmt.Fprint(w, "upstream secret response")
	})
	cookie, csrf := loginAdmin(t, s)
	route := relayConfig(up.URL, "Api-Username").Routes[0]
	route.Provider = "demo"
	route.SetHeaders["Api-Key"] = HeaderRule{Secret: "demo"}
	in := map[string]any{"revision": s.snap.revision, "draft": providerplan.Draft{Create: &providerCreateInput{Family: "relay", Name: "demo", Value: "draft-key", Route: &route}}, "path": "/t/123", "client_values": map[string]string{"Api-Username": "example"}}
	w := adminRequest(s, "POST", "provider-test", in, cookie, csrf)
	if got := proxyResponse[providercheck.Result](t, w, 200); !got.OK || strings.Contains(w.Body.String(), "upstream secret response") || len(s.snap.routes) != 0 {
		t.Fatalf("draft: %+v", got)
	}
}

func TestCustomDraftUsesClientConfigHeaders(t *testing.T) {
	s := testService(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Site") != "demo" || r.URL.Path != "/health" {
			t.Error("missing custom client header or wrong path")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer up.Close()
	cookie, csrf := loginAdmin(t, s)
	ar := Route{Name: "example", Provider: "example", LocalPrefix: "/example/", Upstream: up.URL, AllowHTTP: true, Enabled: true, CallerAuth: Auth{Header: "Authorization", Prefix: "Bearer "}}
	in := map[string]any{"revision": s.snap.revision, "draft": providerplan.Draft{Route: &ar, ConfigYAML: "type: vllm\nheaders:\n  X-Site: demo"}, "path": "/health"}
	w := adminRequest(s, "POST", "provider-test", in, cookie, csrf)
	if got := proxyResponse[providercheck.Result](t, w, 200); !got.OK || len(s.snap.config.Providers) != 0 {
		t.Fatalf("unexpected result: %+v", got)
	}
}

func TestCustomSubpathCheckDoesNotDegradeHealthForAResourceDenial(t *testing.T) {
	s := testService(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") != "fixture" {
			t.Error("missing subpath credential")
		}
		switch r.URL.Path {
		case "/api/ok":
			w.WriteHeader(204)
		case "/api/forbidden":
			w.WriteHeader(403)
		case "/api/unauthorized":
			w.WriteHeader(401)
		default:
			w.WriteHeader(404)
		}
	}))
	defer up.Close()
	ar := Route{Name: "custom", Provider: "custom", LocalPrefix: "/custom/", Enabled: true, AllowHTTP: true, Rules: []RouteRule{{PathPrefix: "/service/", Upstream: up.URL + "/api", SetHeaders: map[string]HeaderRule{"X-Key": {Secret: "key"}}, Allow: []string{"GET /*"}}}}
	configure(t, s, Config{Routes: []Route{ar}}, map[string]material{"key": {Value: "fixture"}})
	cookie, csrf := loginAdmin(t, s)
	for _, tc := range []struct {
		path   string
		status int
	}{{"ok", 204}, {"forbidden", 403}, {"unauthorized", 401}, {"unknown", 404}} {
		w := adminRequest(s, "POST", "providers/custom/test", map[string]string{"path": "/service/" + tc.path}, cookie, csrf)
		reply := proxyResponse[struct {
			providercheck.Result
			Health providerhealth.Summary `json:"health"`
		}](t, w, 200)
		if reply.Route != "custom" || reply.Status != tc.status || reply.Health.Status != "green" || reply.Health.LastTestOK == nil || *reply.Health.LastTestOK != (tc.status == 204) {
			t.Fatalf("%s: %s", tc.path, w.Body)
		}
	}
}
