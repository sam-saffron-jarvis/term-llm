package proxy

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/app/proxy/providerplan"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestBedrockAccountRuntime(t *testing.T) {
	for _, tc := range []struct{ region, runtime string }{
		{"us-west-2", "https://bedrock-runtime.us-west-2.amazonaws.com"},
		{"cn-north-1", "https://bedrock-runtime.cn-north-1.amazonaws.com.cn"},
	} {
		t.Run(tc.region, func(t *testing.T) {
			s := testService(t)
			cookie, csrf := loginAdmin(t, s)
			in := accountInput{Name: "work", Kind: "aws-sigv4", Region: tc.region,
				Credentials: accountCredentials{AccessKeyID: "synthetic-access-id", SecretAccessKey: "synthetic-secret-key"}}
			for path, rr := range map[string]*httptest.ResponseRecorder{
				"accounts": adminRequest(s, "POST", "accounts", in, cookie, csrf),
				"state":    adminRequest(s, "GET", "state", nil, cookie, csrf),
			} {
				body := rr.Body.String()
				if !strings.Contains(body, `"region":"`+tc.region+`"`) || !strings.Contains(body, `"bedrock_runtime_url":"`+tc.runtime+`"`) || strings.Contains(body, "synthetic-") {
					t.Fatalf("%s should expose only the region and regional runtime, not keys (status %d)", path, rr.Code)
				}
			}
			a, err := s.store.account(in.Name)
			if err != nil || !accountOriginAllowed(a, tc.runtime+":443") || accountOriginAllowed(a, "https://bedrock-runtime.eu-west-1.amazonaws.com:443") {
				t.Fatal("suggested runtime and signing policy disagree")
			}
			a.operator.Origins = []string{"https://operator.example.invalid:443"}
			if info := a.publicInfo(); info.BedrockRuntimeURL != "" || info.Region != "" || accountOriginAllowed(a, tc.runtime+":443") {
				t.Fatal("an operator-pinned account must not advertise or allow the regional default")
			}
		})
	}
}

func TestBedrockProviderSetupAndDiscovery(t *testing.T) {
	s := testService(t)
	cookie, csrf := loginAdmin(t, s)
	account := accountInput{Name: "work", Kind: "aws-sigv4", Region: "us-west-2",
		Credentials: accountCredentials{AccessKeyID: "synthetic-access-id", SecretAccessKey: "synthetic-secret-key"}}
	proxyResponse[map[string]any](t, adminRequest(s, "POST", "accounts", account, cookie, csrf), 201)
	const arn = "arn:aws:bedrock:us-west-2:123456789012:application-inference-profile/abc123"
	in := map[string]any{
		"revision": s.snap.revision, "name": "dev", "preset": "bedrock",
		"routes": []providerplan.RouteInput{{Name: "dev", Account: "work", Upstream: "https://bedrock-runtime.us-west-2.amazonaws.com"}},
	}
	// Only validated discovery settings belong on the provider. A failed
	// setup must not leave a route with the same name behind.
	for _, invalid := range []string{"access_key_id", "secret_access_key", "base_url"} {
		in["client"] = map[string]string{invalid: "synthetic-value"}
		if rr := adminRequest(s, "POST", "providers", in, cookie, csrf); rr.Code != 400 || strings.Contains(rr.Body.String(), "synthetic-value") {
			t.Fatalf("expected rejection without echoing %s, got %d", invalid, rr.Code)
		}
	}
	in["client"] = map[string]any{
		"region": "us-west-2", "model": "dev-sonnet46", "models": []string{"dev-sonnet46"},
		"model_map": map[string]string{"dev-sonnet46": arn},
	}
	proxyResponse[map[string]any](t, adminRequest(s, "POST", "providers", in, cookie, csrf), 201)
	token := caller(t, s, "dev")
	req := httptest.NewRequest("GET", "/_proxy/client/v2/providers", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := webtest.Serve(s.ServeHTTP, req)
	if strings.Contains(rr.Body.String(), "synthetic-") || strings.Contains(rr.Body.String(), "bedrock-runtime.") {
		t.Fatal("client discovery exposed signing credentials or the upstream URL")
	}
	out := proxyResponse[struct {
		Providers []clientProviderInfo `json:"providers"`
	}](t, rr, 200)
	if len(out.Providers) != 1 || out.Providers[0].Config == nil {
		t.Fatal("missing Bedrock client settings")
	}
	got := out.Providers[0].Config
	if got.Region != account.Region || got.Model != "dev-sonnet46" || len(got.Models) != 1 || got.Models[0].ID != got.Model || got.ModelMap[got.Model] != arn {
		t.Fatalf("unexpected Bedrock discovery settings: %+v", got)
	}
}
