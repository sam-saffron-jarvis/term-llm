package proxy

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

const bigQuerySnippet = `providers:
  bigquery: {family: relay, label: BigQuery}
routes:
  - name: bigquery
    provider: bigquery
    local_prefix: /bigquery/
    upstream: https://bigquery.googleapis.com/bigquery/v2/projects/example
    allow: [GET =/datasets, POST =/queries]
`

type importPreview struct {
	Added, Changed, Removed, Destinations []string
	GrantsLost                            []string `json:"grants_lost"`
	Token                                 string
}

func previewImport(t *testing.T, s *Service, cookie *http.Cookie, csrf, mode, body string) (importPreview, map[string]any) {
	t.Helper()
	req := map[string]any{"revision": s.snap.revision, "yaml": body, "mode": mode, "preview": true}
	before := s.snap
	preview := proxyResponse[importPreview](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	if s.snap != before || preview.Token == "" {
		t.Fatal("preview must return a token without committing")
	}
	delete(req, "preview")
	req["token"] = preview.Token
	if mode == "replace" {
		req["confirmation"] = "REPLACE"
	}
	return preview, req
}

func TestImportPartialYAML(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	configure(t, s, Config{Routes: []Route{
		{Name: "one", Enabled: true, LocalPrefix: "/one/", Upstream: "https://one.example"},
		{Name: "two", Enabled: true, LocalPrefix: "/two/", Upstream: "https://two.example"},
	}, StripRequestHeaders: []string{"X-Edge"}, Secrets: map[string]SecretRef{"keep": {Stored: "keep"}}}, nil)
	token := caller(t, s, "one", "two")
	before := s.snap
	post := func(req map[string]any, status int) string {
		t.Helper()
		rr := adminRequest(s, "POST", "import", req, cookie, csrf)
		webtest.Status(t, rr, status)
		return rr.Body.String()
	}
	post(map[string]any{"revision": before.revision, "yaml": bigQuerySnippet}, 400)
	p, req := previewImport(t, s, cookie, csrf, "merge", bigQuerySnippet)
	if !slices.Equal(p.Added, []string{"Provider: bigquery", "Route: bigquery"}) || len(p.Removed)+len(p.Changed)+len(p.GrantsLost) != 0 {
		t.Fatalf("unexpected preview: %+v", p)
	}
	r, replace := previewImport(t, s, cookie, csrf, "replace", bigQuerySnippet)
	if !slices.Equal(r.Removed, []string{"Provider: one", "Provider: two", "Route: one", "Route: two", "Secret reference: keep"}) || !slices.Equal(r.GrantsLost, []string{"one", "two"}) {
		t.Fatalf("unexpected replacement: %+v", r)
	}
	for key, v := range map[string]any{"confirmation": "", "token": p.Token, "yaml": bigQuerySnippet + "\n"} {
		bad := maps.Clone(replace)
		bad[key] = v
		post(bad, 400)
	}
	if s.snap != before {
		t.Fatal("unconfirmed import changed active config")
	}
	post(req, 200)
	post(replace, 409)
	if len(s.snap.config.Providers) != 3 || len(s.snap.routes) != 3 || s.snap.config.Secrets["keep"].Stored != "keep" || !slices.Equal(s.snap.config.StripRequestHeaders, []string{"X-Edge"}) {
		t.Fatalf("merge lost settings: %+v", s.snap.config)
	}
	for _, route := range s.snap.routes {
		_, err := s.store.authorize(token, route)
		if (err == nil) != (route.Name != "bigquery") {
			t.Fatalf("unexpected approval after merge: %s %v", route.Name, err)
		}
	}
	p, req = previewImport(t, s, cookie, csrf, "merge", bigQuerySnippet)
	if len(p.Added)+len(p.Removed)+len(p.Changed) != 0 {
		t.Fatalf("identical merge not idempotent: %+v", p)
	}
	current := s.snap
	post(req, 200)
	if s.snap != current {
		t.Fatal("unchanged merge should not advance revision")
	}
	for _, snippet := range []string{strings.Replace(bigQuerySnippet, "BigQuery", "Changed", 1), strings.Replace(bigQuerySnippet, "projects/example", "projects/changed", 1), "strip_request_headers: []"} {
		msg := post(map[string]any{"revision": current.revision, "yaml": snippet, "mode": "merge", "preview": true}, 400)
		if !strings.Contains(msg, "conflict") || s.snap != current {
			t.Fatalf("expected merge conflict: %s", msg)
		}
	}
	_, replace = previewImport(t, s, cookie, csrf, "replace", bigQuerySnippet)
	post(replace, 200)
	if len(s.snap.routes) != 1 || s.snap.routes[0].Name != "bigquery" {
		t.Fatal("confirmed replacement not applied")
	}
	if _, err := s.store.authorize(token, before.routes[0]); err == nil {
		t.Fatal("deleted route retained grant")
	}
}

func TestImportExistingProviderAndSettings(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	configure(t, s, Config{Routes: []Route{{Name: "rest", Provider: "exa", Profile: "exa", Enabled: true, LocalPrefix: "/exa/", Upstream: "https://api.example"}}, Defaults: map[string]string{"search": "rest"}}, nil)
	money := MoneySettings{Timezone: "Australia/Sydney"}
	proxyResponse[map[string]int64](t, adminRequest(s, "PUT", "money", money, cookie, csrf), 200)
	const companion = `routes:
  - name: mcp
    provider: exa
    profile: exa-mcp
    local_prefix: /mcp/
    upstream: https://mcp.example
defaults: {fetch: mcp}
`
	p, req := previewImport(t, s, cookie, csrf, "merge", companion)
	if !slices.Equal(p.Added, []string{"Default: fetch", "Route: mcp"}) {
		t.Fatalf("unexpected preview: %+v", p)
	}
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	if !maps.Equal(s.snap.config.Defaults, map[string]string{"search": "rest", "fetch": "mcp"}) {
		t.Fatal("defaults not merged")
	}
	assertMoneySettingsViews(t, s, money)
	p, _ = previewImport(t, s, cookie, csrf, "replace", "routes: []")
	if !slices.Contains(p.Removed, "Money settings") || !slices.Contains(p.Removed, "Default: search") {
		t.Fatalf("settings omitted from preview: %+v", p)
	}
	for _, tc := range []struct{ mode, yaml string }{
		{"merge", "money: {timezone: UTC}"},
		{"replace", "{}"},
		{"replace", "routes: null"},
		{"unknown", "routes: []"},
		{"merge", "routes: [{name: rest, provider: exa}, {name: rest, provider: exa}]"},
	} {
		rr := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "mode": tc.mode, "yaml": tc.yaml, "preview": true}, cookie, csrf)
		if rr.Code != 400 {
			t.Fatalf("%+v: %d %s", tc, rr.Code, rr.Body)
		}
	}
	s.opts.ConfigFile = "operator-managed"
	if rr := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "yaml": companion, "preview": true}, cookie, csrf); rr.Code != 409 {
		t.Fatalf("file mode: %d %s", rr.Code, rr.Body)
	}
}

func TestImportRelayApprovalImpact(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	_, req := previewImport(t, s, cookie, csrf, "merge", bigQuerySnippet)
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	token := caller(t, s, "bigquery")
	changed := strings.Replace(bigQuerySnippet, "projects/example", "projects/other", 1)
	p, req := previewImport(t, s, cookie, csrf, "replace", changed)
	if len(p.GrantsLost) != 0 || !slices.Equal(p.Changed, []string{"Route: bigquery"}) || !strings.HasSuffix(p.Destinations[0], "; approvals kept") {
		t.Fatalf("unexpected impact: %+v", p)
	}
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	must.NoErr(t, must.ErrOf(s.store.authorize(token, s.snap.routes[0])), "replacement dropped the changed relay's approval")
	// The preview names whatever will stop approved clients.
	p, _ = previewImport(t, s, cookie, csrf, "replace", changed+"    client_values: [x-user, X-Team]\n")
	if len(p.GrantsLost) != 0 || !strings.HasSuffix(p.Destinations[0], "; approvals kept; clients blocked until each has a value for X-Team, X-User") {
		t.Fatalf("new per-client headers: %+v", p)
	}
	for _, body := range []string{"routes: []", strings.Replace(changed, "family: relay, ", "", 1)} {
		if p, _ = previewImport(t, s, cookie, csrf, "replace", body); !slices.Equal(p.GrantsLost, []string{"bigquery"}) {
			t.Fatalf("unexpected impact of %s: %+v", body, p)
		}
	}
}

func TestImportMergeDoesNotChangeExistingTraffic(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	configure(t, s, Config{Routes: []Route{{Name: "one", Enabled: true, LocalPrefix: "/one/", Upstream: "https://one.example"}}}, nil)
	for _, setting := range []string{"strip_request_headers: [Content-Type]", "money: {timezone: Australia/Sydney}"} {
		w := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "preview": true, "mode": "merge", "yaml": bigQuerySnippet + setting}, cookie, csrf)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "conflict") {
			t.Errorf("merge should block changes to global settings: %d %s", w.Code, w.Body)
		}
	}
}

func TestImportRequiresRestorableExportSize(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	largeLabel := strings.Repeat("a", maxConfig/2)
	initial := Config{Providers: map[string]Provider{"one": {Label: largeLabel}}, Routes: []Route{{Name: "one", Enabled: true, LocalPrefix: "/one/", Upstream: "https://one.example"}}}
	configure(t, s, initial, nil)
	check := func(mode, body string) {
		t.Helper()
		rr := adminRequest(s, "POST", "import", map[string]any{"revision": s.snap.revision, "yaml": body, "preview": true, "mode": mode}, cookie, csrf)
		if rr.Code != 400 || !strings.Contains(rr.Body.String(), "1 MiB") {
			t.Fatalf("%s accepted an unusable backup: %d %.200s", mode, rr.Code, rr.Body.String())
		}
	}
	check("merge", strings.Replace(bigQuerySnippet, "BigQuery", largeLabel, 1))
	initial.Providers["one"] = Provider{Label: largeLabel + largeLabel}
	configure(t, s, initial, nil)
	check("replace", bigQuerySnippet)
}

func TestImportWarnsWhenApprovedRouteChangesDestination(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	proxyResponse[map[string]any](t, adminRequest(s, "PUT", "secrets", map[string]string{"name": "key", "value": "not-for-display"}, cookie, csrf), 200)
	configure(t, s, Config{Routes: []Route{route("service", "/service/", "https://before.example/hidden-path", "X-Local", "key")}}, s.snap.secrets)
	token := caller(t, s, "service")
	const change = `providers: {service: {label: service}}
routes:
 - name: service
   provider: service
   upstream: https://after.example/another-private-path
   local_prefix: /service/
   set_headers:
     Authorization: {secret: key, prefix: 'Bearer '}
     X-Static: {value: private-literal}
`
	p, req := previewImport(t, s, cookie, csrf, "replace", change)
	details := strings.Join(p.Destinations, " ")
	for _, want := range []string{"service", "before.example", "after.example", "secret: key", "approvals kept", "caller authentication changed"} {
		if !strings.Contains(details, want) {
			t.Errorf("preview missing %s: %s", want, details)
		}
	}
	for _, private := range []string{"hidden-path", "another-private-path", "not-for-display", "private-literal", "Bearer "} {
		if strings.Contains(details, private) {
			t.Fatal("destination preview disclosed private data")
		}
	}
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	must.NoErr(t, must.ErrOf(s.store.authorize(token, s.snap.routes[0])), "approval impact disagrees with preview")
}

func TestImportPinsPreviewedSRVOrigin(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	target := "https://first.example/v1"
	stubUpstreamSRV(t, func(string) (string, error) { return target, nil })
	const body = `providers: {service: {label: service}}
routes:
 - {name: service, provider: service, upstream: 'srv://_inference._tcp.example.test/v1', local_prefix: /service/}`
	p, req := previewImport(t, s, cookie, csrf, "merge", body)
	if !strings.Contains(strings.Join(p.Destinations, " "), "first.example") {
		t.Fatal("resolved destination missing from preview")
	}
	target = "https://second.example/v1"
	webtest.Status(t, adminRequest(s, "POST", "import", req, cookie, csrf), 400, "unexpected new destination accepted")
	_, req = previewImport(t, s, cookie, csrf, "merge", body)
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	target = "https://third.example/v1"
	_, req = previewImport(t, s, cookie, csrf, "replace", strings.Replace(body, "label: service", "label: Changed", 1))
	proxyResponse[map[string]int64](t, adminRequest(s, "POST", "import", req, cookie, csrf), 200)
	if s.snap.routes[0].Upstream != "https://second.example/v1" {
		t.Fatal("replacement unexpectedly moved an unchanged SRV destination")
	}
}
