package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/awsauth"
	"github.com/term-llm/term-llm/internal/proxyprofile"
)

func TestBedrockResponsesPathPolicy(t *testing.T) {
	const responses = "/openai/v1/responses"
	everything := []string{"POST /*", "GET /*", "DELETE /*"}
	for _, tc := range []struct {
		name, method, path string
		allow              []string
		want               bool
	}{
		{"unrestricted route", "POST", responses, nil, true},
		{"named by the route", "POST", responses, []string{"POST /model/", "POST " + responses}, true},
		{"route limited to model paths", "POST", responses, []string{"POST /model/"}, false},
		{"model path still works", "POST", "/model/global.openai.gpt-6-luna/converse", nil, true},
		{"stored response", "GET", responses + "/resp_1", everything, false},
		{"stored response deletion", "DELETE", responses + "/resp_1", everything, false},
		{"cancel", "POST", responses + "/resp_1/cancel", everything, false},
		{"wrong method", "GET", responses, everything, false},
		{"trailing slash", "POST", responses + "/", everything, false},
		{"chat completions", "POST", "/openai/v1/chat/completions", everything, false},
		{"encoded separator", "POST", "/openai%2Fv1/responses", everything, false},
		{"encoded letter", "POST", "/openai/v1/%72esponses", everything, false},
		{"nested", "POST", "/model/x/openai/v1/responses", everything, false},
		{"dot segment", "POST", "/openai/v1/../v1/responses", everything, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			account := accountRecord{AccountInfo: AccountInfo{Kind: "aws-sigv4"}, operator: accountOperator{Region: "us-west-2"}}
			req := httptest.NewRequest(tc.method, "https://bedrock-runtime.us-west-2.amazonaws.com"+tc.path, nil)
			target := *req.URL
			target.Path, target.RawPath = "", ""
			route := activeRoute{Route: Route{Account: "account", Allow: tc.allow}, target: &target}
			if got := accountPolicyAllows(account, route.Route, tc.method, tc.path); got != tc.want {
				t.Errorf("route policy = %v, want %v", got, tc.want)
			}
			if got := accountRequestAllowed(account, req, route); got != tc.want {
				t.Errorf("signing policy = %v, want %v", got, tc.want)
			}
		})
	}
}

// The provider's own project setting reaches Responses, signed. A worker's never
// does, and Claude calls don't name a project beside an application profile.
func TestBedrockResponsesSignedWithProviderProject(t *testing.T) {
	const payload = `{"model":"global.openai.gpt-6-luna","input":"synthetic","store":false}`
	var project, signed string
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != payload {
			t.Error("signer changed the body")
		}
		project = strings.Join(r.Header.Values("OpenAI-Project"), ",")
		signed = r.Header.Get("Authorization")
		expected := r.Clone(r.Context())
		expected.URL.Scheme, expected.URL.Host = "https", r.Host
		expected.Header.Del("Authorization")
		stamp, err := time.Parse("20060102T150405Z", r.Header.Get("X-Amz-Date"))
		if err != nil {
			t.Error(err)
			return
		}
		sum := sha256.Sum256(body)
		err = awsauth.SignV4(expected, hex.EncodeToString(sum[:]), awsauth.Credentials{AccessKeyID: "synthetic-access-key", SecretAccessKey: "synthetic-secret-key"}, "bedrock", "us-west-2", stamp)
		if err != nil || expected.Header.Get("Authorization") != signed {
			t.Error("signature does not cover the forwarded request")
		}
		io.WriteString(w, "ok")
	}))
	defer up.Close()

	for _, tc := range []struct {
		name, path, configured, want string
	}{
		{"configured project", "/openai/v1/responses", "proj_operator", "proj_operator"},
		{"no project", "/openai/v1/responses", "", ""},
		{"Claude call", "/model/profile/invoke", "proj_operator", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := testService(t)
			a := testAccount(t, s, "aws-sigv4", up, false)
			a.operator.Region = "us-west-2"
			a.credentials = accountCredentials{AccessKeyID: "synthetic-access-key", SecretAccessKey: "synthetic-secret-key"}
			if err := s.store.replaceAccount(context.Background(), a, 1); err != nil {
				t.Fatal(err)
			}
			r := accountRoute(up.URL)
			r.Provider, r.Upstream = "work", up.URL
			r.Allow = []string{"POST /model/", "POST /openai/v1/responses"}
			provider := Provider{Label: "Work"}
			if tc.configured != "" {
				provider.Client = &proxyprofile.ClientProviderConfig{Headers: map[string]string{"OpenAI-Project": tc.configured}}
			}
			configure(t, s, Config{Routes: []Route{r}, Providers: map[string]Provider{"work": provider}}, nil)
			if err := s.validateAccounts(s.snap); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/account"+tc.path, bytes.NewReader([]byte(payload)))
			req.Header.Set("Authorization", "Bearer "+caller(t, s, r.Name))
			req.Header.Set("OpenAI-Project", "proj_worker")
			project, signed = "unset", ""
			rr := httptest.NewRecorder()
			s.ServeHTTP(rr, req)
			if rr.Code != 200 {
				t.Fatalf("status %d: %s", rr.Code, rr.Body.String())
			}
			if project != tc.want {
				t.Errorf("project = %q, want %q", project, tc.want)
			}
			if got := strings.Contains(signed, "openai-project"); got != (tc.want != "") {
				t.Errorf("project signed = %v in %s", got, signed)
			}
		})
	}
}
