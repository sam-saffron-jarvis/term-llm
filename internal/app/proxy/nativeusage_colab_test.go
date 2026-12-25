package proxy

import (
	"errors"
	"net/http"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/exchange"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestNativeUsageColabRelay(t *testing.T) {
	s := testService(t)
	const origin = "https://colab.research.google.com"
	cfg := relayConfig(origin)
	cfg.Routes[0].Allow = []string{"GET =/tun/m/ccu-info"}
	cfg.Routes[0].SetHeaders = map[string]HeaderRule{"Authorization": {Exchange: "colab", Prefix: "Bearer "}}
	cfg.Exchanges = map[string]exchange.Config{"colab": {
		Type: "oauth2_refresh_token", Secret: "google", TokenURL: "https://oauth2.googleapis.com/token", AllowedOrigin: origin,
	}}
	secrets := map[string]material{"google": {Format: "json", Value: `{"client_id":"example.apps.googleusercontent.com","client_secret":"example-secret","refresh_token":"example-refresh"}`}}
	configure(t, s, cfg, secrets)
	sources := s.nativeUsageSources()
	if len(sources) != 1 || sources[0].ID != "relay-api" {
		t.Fatal("missing usage source")
	}
	s.transport.RegisterProtocol("https", nativeUsageTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != origin+"/tun/m/ccu-info?authuser=0" || r.Method != "GET" || r.Header.Get("X-Colab-Client-Agent") != "colab-cli" || r.Header.Get("Authorization") != "Bearer test-access" {
			t.Fatal("unexpected quota request")
		}
		return nativeUsageFixture(200, `{"currentBalance":1,"consumptionRateHourly":0,"assignmentsCount":0}`), nil
	}))
	must.NoErr(t, must.ErrOf(s.requestNativeUsage(t.Context(), func() bool { return true }, "colab", "test-access", "")))
	// A JWT relay targeting the same origin must not start minting on a timer.
	refresh := cfg.Exchanges["colab"]
	cfg.Exchanges["colab"] = exchange.Config{
		Type: exchange.TypeJWTBearer, Secret: "google", TokenURL: "https://issuer.example/token", AllowedOrigin: origin,
		Signing: exchange.Signing{Algorithm: "RS256", KeyField: "rsa"},
		Claims:  exchange.Claims{IssuerField: "issuer", Audience: "https://issuer.example/token"},
	}
	configure(t, s, cfg, map[string]material{"google": {Format: "json", Value: exchangeTestKey(t, "example")}})
	if len(s.nativeUsageSources()) != 0 {
		t.Fatal("polling an unrelated exchange")
	}
	cfg.Exchanges["colab"] = refresh
	cfg.Routes[0].Allow = []string{"GET =/tun/m/assignments"}
	configure(t, s, cfg, secrets)
	if len(s.nativeUsageSources()) != 0 {
		t.Fatal("polling despite missing permission")
	}
	if _, err := sources[0].Fetch(t.Context()); !errors.Is(err, errNativeUsageChanged) {
		t.Fatalf("stale source admitted: %v", err)
	}
}
