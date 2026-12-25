package proxy

import (
	"net/http"
	"slices"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

// An administrator fixing a route's upstream must not silently revoke the
// clients already approved for it; deleting the route still does.
func TestAdminRouteEditKeepsGrants(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	r := Route{Name: "frontier", LocalPrefix: "/frontier/", Upstream: "https://upstream.example/v1/chat/completions", Enabled: true}
	if w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{r}}, cookie, csrf); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	_, token, err := s.store.createCaller("dev", []string{"frontier"}, s.snap)
	must.NoErr(t, err)
	before := s.snap.routes[0].authority

	r.Upstream = "https://upstream.example/v1"
	if w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{r}}, cookie, csrf); w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	if s.snap.routes[0].authority == before {
		t.Fatal("upstream edit did not change the route authority; test is not exercising rebinding")
	}
	must.NoErr(t, must.ErrOf(s.store.authorize(token, s.snap.routes[0])), "route edit dropped the client's grant")

	webtest.Status(t, adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{}}, cookie, csrf), 200)
	if n := proxyCount(t, s.store, "SELECT count(*) FROM grants"); n != 0 {
		t.Fatalf("deleted route kept %d grants", n)
	}
}

// Relays and their credential exchanges follow the same rule, whichever admin
// endpoint saves the edit.
func TestAdminEditsKeepRelayGrants(t *testing.T) {
	const tokenURL, origin = "https://idp.example.test/token", "https://api.example.test"
	type request struct {
		path string
		body map[string]any
	}
	routeEdit := func(edit func(*Route)) func(*Service) request {
		return func(s *Service) request {
			routes := slices.Clone(s.snap.config.Routes)
			edit(&routes[0])
			return request{"config", map[string]any{"routes": routes, "providers": s.snap.config.Providers}}
		}
	}
	for name, edit := range map[string]func(*Service) request{
		"upstream":      routeEdit(func(r *Route) { r.Upstream += "/v2" }),
		"allow entries": routeEdit(func(r *Route) { r.Allow = []string{"GET /*"} }),
		"managed header": routeEdit(func(r *Route) {
			r.SetHeaders = map[string]HeaderRule{"Authorization": r.SetHeaders["Authorization"], "X-New": {Value: new("v")}}
		}),
		"client token header":       routeEdit(func(r *Route) { r.CallerAuth = Auth{Header: "X-Other-Token"} }),
		"per-client header removed": routeEdit(func(r *Route) { r.ClientValues = nil }),
		"exchange scope": func(s *Service) request {
			ex := s.snap.config.Exchanges["ex"]
			ex.Scope = "read write"
			return request{"exchanges", map[string]any{"name": "ex", "exchange": ex}}
		},
		"exchange identity": func(*Service) request {
			return request{"secrets", map[string]any{"name": "oauth", "format": "json", "replace": true, "value": customRefreshSecret(t, "rt-2", tokenURL, origin)}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := testService(t)
			cookie, csrf := loginAdmin(t, s)
			put := func(r request) {
				t.Helper()
				if r.path != "secrets" {
					r.body["revision"] = s.snap.revision
				}
				if w := adminRequest(s, "PUT", r.path, r.body, cookie, csrf); w.Code != http.StatusOK {
					t.Fatalf("PUT %s: %d %s", r.path, w.Code, w.Body)
				}
			}
			put(request{"secrets", map[string]any{"name": "oauth", "format": "json", "value": customRefreshSecret(t, "rt-1", tokenURL, origin)}})
			put(request{"exchanges", map[string]any{"name": "ex", "exchange": exchange.Config{Type: exchange.TypeRefreshToken, Secret: "oauth", TokenURL: tokenURL, AllowedOrigin: origin, Scope: "read"}}})
			cfg := relayConfig(origin, "Api-Username")
			cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "ex", Prefix: "Bearer "}}
			put(request{"config", map[string]any{"routes": cfg.Routes, "providers": cfg.Providers}})
			client := relayClient(t, s, "Alice", "alice")
			before := s.snap.routes[0].authority

			put(edit(s))
			if s.snap.routes[0].authority == before {
				t.Fatal("edit did not change the relay authority; test is not exercising rebinding")
			}
			must.NoErr(t, must.ErrOf(s.store.authorize(client.Token, s.snap.routes[0])), "edit dropped the client's grant")
		})
	}
}

// Approval for a relay says nothing about another kind of route given its name.
func TestGrantsDoNotCrossBetweenRelayAndOtherRoutes(t *testing.T) {
	relay := relayConfig("https://api.example.test")
	relay.Routes[0].SetHeaders = nil
	other := Config{Providers: map[string]Provider{"relay-api": {}}, Routes: []Route{{Name: "relay-route", Provider: "relay-api", LocalPrefix: "/relay/", Upstream: "https://api.example.test", Enabled: true}}}
	for name, configs := range map[string][2]Config{"relay to other": {relay, other}, "other to relay": {other, relay}} {
		t.Run(name, func(t *testing.T) {
			s := testService(t)
			cookie, csrf := loginAdmin(t, s)
			save := func(c Config) {
				t.Helper()
				if w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": c.Routes, "providers": c.Providers}, cookie, csrf); w.Code != http.StatusOK {
					t.Fatal(w.Code, w.Body)
				}
			}
			save(configs[0])
			token := caller(t, s, "relay-route")
			save(configs[1])
			if _, err := s.store.authorize(token, s.snap.routes[0]); err == nil {
				t.Fatal("grant carried over to a different kind of route")
			}
			if n := proxyCount(t, s.store, "SELECT count(*) FROM grants"); n != 0 {
				t.Fatalf("kept %d stale grants", n)
			}
		})
	}
}
