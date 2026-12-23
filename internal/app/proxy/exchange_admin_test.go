package proxy

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"gopkg.in/yaml.v3"
)

func exchangeTestKey(t *testing.T, issuer string) string {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	private := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	data, err := json.Marshal(map[string]string{"issuer": issuer, "rsa": string(private), "unrelated": "sensitive-content"})
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
func exchangeDefinition() exchange.Config {
	return exchange.Config{Type: "oauth2_jwt_bearer", Secret: "signing", TokenURL: "https://issuer.example/token", AllowedOrigin: "https://api.example", Signing: exchange.Signing{Algorithm: "RS256", KeyField: "rsa"}, Claims: exchange.Claims{IssuerField: "issuer", Audience: "https://issuer.example"}, Scope: "reports.read"}
}
func TestExchangeAdminLifecycle(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	request := func(method, path string, in any, want int) *httptest.ResponseRecorder {
		t.Helper()
		rr := adminRequest(s, method, path, in, cookie, csrf)
		if rr.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, rr.Code, rr.Body)
		}
		if strings.Contains(rr.Body.String(), "PRIVATE KEY") || strings.Contains(rr.Body.String(), "sensitive-content") {
			t.Fatalf("%s leaked signing secret", path)
		}
		return rr
	}
	putSecret := func(issuer string, replace bool) {
		t.Helper()
		request("PUT", "secrets", map[string]any{"name": "signing", "value": exchangeTestKey(t, issuer), "format": "json", "replace": replace}, 200)
	}
	putSecret("service-one", false)
	definition := exchangeDefinition()
	save := func(want int) {
		t.Helper()
		request("PUT", "exchanges", map[string]any{"revision": s.snap.revision, "name": "reports", "exchange": definition}, want)
	}
	save(200)
	request("PUT", "exchanges", map[string]any{"revision": 0, "name": "reports", "exchange": definition}, 409)
	request("DELETE", "secrets", map[string]any{"name": "signing"}, 409)
	cfg := relayConfig("https://api.example/base")
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "reports", Prefix: "Bearer "}}
	request("PUT", "config", map[string]any{"revision": s.snap.revision, "routes": cfg.Routes, "providers": cfg.Providers}, 200)
	if s.snap.routes[0].exchange == nil {
		t.Fatal("route edit dropped exchange")
	}
	request("DELETE", "exchanges", map[string]any{"name": "reports", "revision": s.snap.revision}, 409)
	state := request("GET", "state", nil, 200).Body.String()
	if !strings.Contains(state, `"issuer":"service-one"`) || !strings.Contains(state, `"key_fields":["rsa"]`) {
		t.Fatal("missing public metadata")
	}
	exported := request("GET", "export", nil, 200).Body.String()
	_, restore := previewImport(t, s, cookie, csrf, "merge", exported)
	request("POST", "import", restore, 200)
	_, addition := previewImport(t, s, cookie, csrf, "merge", bigQuerySnippet)
	request("POST", "import", addition, 200)
	if s.snap.routes[0].exchange == nil || len(s.snap.config.Exchanges) != 1 {
		t.Fatal("merge removed the existing exchange")
	}
	token := caller(t, s, "relay-route")
	approved := func() {
		t.Helper()
		if _, err := s.store.authorize(token, s.snap.routes[0]); err != nil {
			t.Fatalf("exchange edit dropped the client's grant: %v", err)
		}
	}
	health := s.snap.routes[0].healthFingerprint
	putSecret("service-one", true)
	if s.snap.routes[0].healthFingerprint == health {
		t.Fatal("old health evidence retained after key rotation")
	}
	approved()
	definition.AssertionLifetimeSeconds = 180
	save(200)
	approved()
	putSecret("service-two", true)
	approved()
	definition.Scope = "reports.all"
	save(200)
	approved()
	definition.AllowedOrigin = "https://different.example"
	save(400)
	request("DELETE", "providers/relay-api", map[string]any{"revision": s.snap.revision}, 200)
	if s.snap.exchanges["reports"] == nil {
		t.Fatal("deleting a relay removed the exchange")
	}
	request("DELETE", "exchanges", map[string]any{"name": "reports", "revision": s.snap.revision}, 200)
	request("DELETE", "secrets", map[string]any{"name": "signing"}, 200)
}
func TestExchangeBindingsRejectUnsafeRoutes(t *testing.T) {
	secrets := map[string]material{"signing": {Value: exchangeTestKey(t, "service"), Format: "json"}}
	for _, tc := range []struct {
		name, upstream, header string
		rule                   HeaderRule
	}{
		{"static", "https://api.example", "Authorization", HeaderRule{Secret: "signing"}},
		{"other-origin", "https://other.example", "Authorization", HeaderRule{Exchange: "reports", Prefix: "Bearer "}},
		{"other-header", "https://api.example", "X-Other", HeaderRule{Exchange: "reports", Prefix: "Bearer "}},
		{"mixed", "https://api.example", "Authorization", HeaderRule{Exchange: "reports", Prefix: "Bearer ", Value: new("test")}},
		{"unavailable", "https://api.example", "Authorization", HeaderRule{Exchange: "missing", Prefix: "Bearer "}},
	} {
		c := relayConfig(tc.upstream)
		c.Routes[0].SetHeaders = map[string]HeaderRule{tc.header: tc.rule}
		c.Exchanges = map[string]exchange.Config{"reports": exchangeDefinition()}
		if _, err := compile(c, 1, secrets); err == nil {
			t.Errorf("accepted %s", tc.name)
		}
	}
}

func TestExchangeFileModeProvisionAfterStartup(t *testing.T) {
	initial := testService(t)
	opts := initial.opts
	if err := initial.Close(); err != nil {
		t.Fatal(err)
	}
	cfg := relayConfig("https://api.example")
	cfg.Secrets = map[string]SecretRef{"signing": {Stored: "signing", Format: "json"}}
	cfg.Exchanges = map[string]exchange.Config{"reports": exchangeDefinition()}
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "reports", Prefix: "Bearer "}}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	opts.ConfigFile = filepath.Join(t.TempDir(), "proxy.yaml")
	if err := os.WriteFile(opts.ConfigFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	cookie, csrf := loginAdmin(t, s)
	pending := s.snap.exchanges["reports"]
	if _, err := pending.Token(t.Context()); err == nil || pending.Status().LastError == "" {
		t.Fatal("missing signing secret did not fail closed")
	}
	token := caller(t, s, "relay-route")
	if rr := relayRequest(s, token, "GET", "/posts.json", nil, nil); rr.Code != 502 {
		t.Fatalf("unavailable route: %d", rr.Code)
	}
	rr := adminRequest(s, "PUT", "secrets", map[string]any{"name": "signing", "format": "json", "value": exchangeTestKey(t, "service")}, cookie, csrf)
	if rr.Code != 200 || s.snap.exchanges["reports"].Status().Issuer != "service" {
		t.Fatalf("provisioning: %d %s", rr.Code, rr.Body)
	}
	if _, err := s.store.authorize(token, s.snap.routes[0]); err != nil {
		t.Fatalf("storing the signing secret dropped the client's grant: %v", err)
	}
}
