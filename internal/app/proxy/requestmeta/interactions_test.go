package requestmeta

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func observeInteractionsFixture(t *testing.T, method, root, endpoint, body string) Metadata {
	t.Helper()
	// The local alias and provider profile deliberately say nothing about the
	// wire family. Pass the rewritten endpoint as the forwarding owner does.
	req := httptest.NewRequest(method, "/gemini-paid"+endpoint+"?key=private-key", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	target, err := url.Parse("https://fixture.invalid" + root)
	if err != nil {
		t.Fatal(err)
	}
	o := ForRequest(req.Body, req, target, strings.TrimPrefix(endpoint, "/"), "unrelated-profile", target.String())
	got, err := io.ReadAll(o)
	if err != nil || string(got) != body {
		t.Fatalf("forwarded request differs: %v", err)
	}
	if err := o.Close(); err != nil {
		t.Fatal(err)
	}
	return o.Finalize()
}

func TestInteractionsRequestMetadata(t *testing.T) {
	const body = `{
		"model":"lyria-3.5",
		"generation_config":{
			"thinking_level":"xhigh","thinking_summaries":"auto","max_output_tokens":0,
			"temperature":0.7,"top_p":0.9,"stop_sequences":["PRIVATE-STOP"],
			"tool_choice":{"mode":"any","tools":["PRIVATE-TOOL"]}
		},
		"stream":false,"background":false,"service_tier":"standard",
		"input":[{"type":"text","text":"PRIVATE-PROMPT"},{"type":"audio","data":"PRIVATE-AUDIO"}],
		"tools":[{"type":"function","name":"PRIVATE-NAME"}],
		"continuation_token":"PRIVATE-TOKEN","previous_interaction_id":"PRIVATE-ID",
		"agent":"PRIVATE-AGENT","labels":{"custom":"PRIVATE-LABEL"},
		"generationConfig":null,"temperature":null,"top_p":null
	}`
	for _, tt := range []struct{ root, endpoint string }{
		{"", "/interactions"},
		{"", "/v1/interactions"},
		{"", "/v1beta/interactions"},
		{"/v1", "/interactions"},
		{"/v1beta/", "/interactions"},
		{"/custom%2Froot/", "/v1beta/interactions"},
	} {
		t.Run(tt.root+"+"+tt.endpoint, func(t *testing.T) {
			m := observeInteractionsFixture(t, http.MethodPost, tt.root, tt.endpoint, body)
			got, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			const want = `{"state":"observed","protocol":"gemini_interactions","model":"lyria-3.5","reasoning_effort":"xhigh","reasoning_summary":"auto","output_limit":0,"service_tier":"standard","stream":false,"background":false}`
			if string(got) != want {
				t.Fatalf("metadata = %s, want %s", got, want)
			}
		})
	}
}

func TestInteractionsEndpointEvidence(t *testing.T) {
	for _, tt := range []struct{ method, endpoint string }{
		{http.MethodGet, "/interactions"},
		{http.MethodPut, "/v1/interactions"},
		{"post", "/interactions"},
		{http.MethodPost, "/v1beta/interactions/id"},
		{http.MethodPost, "/interactions/"},
		{http.MethodPost, "/other/v1beta/interactions"},
		{http.MethodPost, "/foo/../interactions"},
		{http.MethodPost, "/v1//interactions"},
		{http.MethodPost, "/v2/interactions"},
		{http.MethodPost, "/v1beta/%69nteractions"},
		{http.MethodPost, "/v1beta%2Finteractions"},
	} {
		t.Run(tt.method+" "+tt.endpoint, func(t *testing.T) {
			m := observeInteractionsFixture(t, tt.method, "/gateway/", tt.endpoint, `{"model":"lyria-3.5"}`)
			if m != (Metadata{State: "unsupported"}) {
				t.Fatalf("unexpected metadata: %+v", m)
			}
		})
	}
	if got := protocolFor(http.MethodPost, "/actual/other", "/interactions"); got != "" {
		t.Fatalf("inconsistent path classified as %q", got)
	}
	req := httptest.NewRequest(http.MethodPost, "/interactions/other", strings.NewReader(`{"model":"lyria-3.5"}`))
	req.Header.Set("Content-Type", "application/json")
	// Neither an alias nor the configured root's last segment is the endpoint.
	target := &url.URL{Scheme: "https", Host: "fixture.invalid", Path: "/v1beta/interactions"}
	o := ForRequest(req.Body, req, target, "other", "gemini_interactions", target.String())
	if m := o.Finalize(); m != (Metadata{State: "unsupported"}) {
		t.Fatalf("alias or upstream root alone selected protocol: %+v", m)
	}
}

func TestInteractionsSettingValidationAndScope(t *testing.T) {
	for _, tier := range []string{"standard", "flex", "priority"} {
		m := observeInteractionsFixture(t, http.MethodPost, "", "/interactions", `{"stream":true,"service_tier":"`+tier+`"}`)
		if m.State != "observed" || m.ServiceTier != tier || m.Stream == nil || !*m.Stream || m.Model != "" {
			t.Fatalf("unexpected metadata: %+v", m)
		}
	}
	for _, field := range []string{
		`"model":"PRIVATE model text"`,
		`"model":"` + strings.Repeat("m", 129) + `"`,
		`"generation_config":null`,
		`"generation_config":{"thinking_level":"HIGH"}`,
		`"generation_config":{"thinking_summaries":{"text":"PRIVATE"}}`,
		`"generation_config":{"max_output_tokens":"7"}`,
		`"generation_config":{"max_output_tokens":2147483648}`,
		`"stream":"false"`,
		`"background":"false"`,
		`"service_tier":"default"`,
		`"service_tier":null`,
	} {
		t.Run(field, func(t *testing.T) {
			m := observeInteractionsFixture(t, http.MethodPost, "", "/interactions", "{"+field+"}")
			if m != (Metadata{State: "invalid", Protocol: "gemini_interactions"}) {
				t.Fatalf("unexpected metadata: %+v", m)
			}
		})
	}
	for _, body := range []string{
		`{"model":"lyria-3.5","model":"lyria-3-pro-preview"}`,
		`{"model":"lyria-3.5","generation_config":{"max_output_tokens":1,"max_output_tokens":2}}`,
		`{"model":"lyria-3.5","input":[{"text":"PRIVATE","text":"OTHER"}]}`,
		`{"model":"lyria-3.5"} {`,
	} {
		m := observeInteractionsFixture(t, http.MethodPost, "", "/interactions", body)
		if m != (Metadata{State: "invalid", Protocol: "gemini_interactions"}) {
			t.Fatalf("ambiguous or malformed JSON yielded metadata: %+v", m)
		}
	}
	m := observeInteractionsFixture(t, http.MethodPost, "", "/interactions", `{"generation_config.thinking_level":"high","generation_config.max_output_tokens":9,"request":{"model":"other"}}`)
	if m != (Metadata{State: "observed", Protocol: "gemini_interactions"}) {
		t.Fatalf("alternate field locations yielded metadata: %+v", m)
	}
	m = observeInteractionsFixture(t, http.MethodPost, "/v1beta", "/models/gemini-test:generateContent", `{"model":"body-model","generation_config":null,"stream":null,"generationConfig":{"maxOutputTokens":7}}`)
	if m.State != "observed" || m.Protocol != "gemini" || m.Model != "gemini-test" || m.OutputLimit == nil || *m.OutputLimit != 7 || m.Stream != nil || m.ServiceTier != "" {
		t.Fatalf("Gemini RPC observation changed: %+v", m)
	}
}
