package debugheaders

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRecordHeaderValues(t *testing.T) {
	const secret = "known-secret"
	longBeta := strings.Repeat("some-feature-2026-01-01,", 25) + "last-beta-2026-02-02"
	for _, tc := range []struct {
		name, header string
		values       []string
		patterns     []string // nil selects the defaults
		configured   bool
		want         string
	}{
		{name: "long beta list", header: "Anthropic-Beta", values: []string{longBeta}, want: longBeta},
		{name: "repeated header", header: "Anthropic-Beta", values: []string{"one", "two"}, want: "one, two"},
		{name: "unknown header", header: "X-Brand-New", values: []string{"value"}, want: "value"},
		{name: "oversize value is marked", header: "User-Agent", values: []string{strings.Repeat("u", 2001)}, want: strings.Repeat("u", 2000) + "…"},
		{name: "known secret in shown header", header: "Anthropic-Beta", values: []string{"one," + secret}, want: "one,[redacted]"},
		{name: "configured header", header: "Anthropic-Beta", values: []string{"operator"}, configured: true, want: "[redacted]"},
		{name: "custom pattern adds a name", header: "X-Brand-New", values: []string{"value"}, patterns: []string{"auth", "BRAND"}, want: "[redacted]"},
		{name: "custom pattern shows a default name", header: "X-Session-Id", values: []string{"value"}, patterns: []string{"auth"}, want: "value"},
		{name: "configured header ignores pattern", header: "X-Vendor", values: []string{"operator"}, patterns: []string{}, configured: true, want: "[redacted]"},
		{name: "caller credential ignores pattern", header: "X-Caller", values: []string{"credential"}, patterns: []string{}, want: "[redacted]"},
		{name: "authorization ignores pattern", header: "Authorization", values: []string{"Bearer oc_sk_123456789"}, patterns: []string{}, want: "Bearer oc_…"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.patterns == nil {
				tc.patterns = DefaultNamePatterns()
			}
			names, err := CompileNames(tc.patterns)
			must.NoErr(t, err)
			var got Summary
			transport := Transport{
				CallerHeader: "X-Caller",
				Names:        names,
				Redact:       func(v string) string { return strings.ReplaceAll(v, secret, "[redacted]") },
				Observe: func(_ string, data []byte) {
					must.NoErr(t, json.Unmarshal(data, &got))
				},
			}
			if tc.configured {
				transport.Substitutions = http.Header{tc.header: tc.values}
			}
			transport.Record(UpstreamRequest, http.Header{tc.header: tc.values}, 0)
			if len(got.Fields) != 1 || got.Fields[0].Value != tc.want || got.Fields[0].Count != len(tc.values) {
				t.Fatalf("fields = %+v; want value %q", got.Fields, tc.want)
			}
		})
	}
}

func TestDefaultNamePatterns(t *testing.T) {
	names, err := CompileNames(DefaultNamePatterns())
	must.NoErr(t, err)
	for hidden, headers := range map[bool][]string{
		true: {
			"Authorization", "Proxy-Authorization", "Www-Authenticate", "Cookie", "Set-Cookie", "Api-Key", "X-Api-Key",
			"X-Goog-Api-Key", "X-Auth-Token", "X-Amz-Security-Token", "X-Amzn-Oidc-Accesstoken", "X-Xai-Token-Auth",
			"X-Csrf-Token", "X-Client-Secret", "X-Hub-Signature-256", "Cf-Access-Jwt-Assertion", "X-Github-Otp",
			"Ok-Access-Passphrase", "Mcp-Session-Id", "X-Claude-Code-Session-Id",
		},
		false: {
			"Accept", "Content-Type", "User-Agent", "Anthropic-Beta", "Anthropic-Version", "Openai-Beta", "X-App",
			"Anthropic-Dangerous-Direct-Browser-Access", "X-Claude-Code-Request-Class", "X-Claude-Code-Prompt-Id",
			"X-Claude-Code-Sandy-Plover", "X-Client-Request-Id", "X-Stainless-Runtime-Version", "Retry-After",
			"Anthropic-Ratelimit-Input-Tokens-Remaining", "X-Ratelimit-Limit-Tokens", "Request-Id",
			"Location", "Referer",
		},
	} {
		for _, name := range headers {
			if names.Hides(name) != hidden {
				t.Errorf("%s hidden = %v; want %v", name, !hidden, hidden)
			}
		}
	}
}

func TestCompileNames(t *testing.T) {
	f, err := CompileNames([]string{" auth ", "", "^x-(a|b)$"})
	if err != nil || !slices.Equal(f.Patterns(), []string{"auth", "^x-(a|b)$"}) {
		t.Fatalf("patterns = %v, %v", f, err)
	}
	if !(*NameFilter)(nil).Hides("Accept") {
		t.Error("missing filter must hide everything")
	}
	if empty, err := CompileNames(nil); err != nil || empty.Patterns() == nil || empty.Hides("X-Secret") {
		t.Errorf("empty list = %v, %v; want a non-nil list hiding nothing", empty, err)
	}
	for want, patterns := range map[string][]string{
		`pattern 2: missing closing ): "auth("`: {"key", "auth("},
		"pattern 1: use one line":               {"a\nb"},
		"at most 256 bytes":                     {strings.Repeat("a", 257)},
		"use at most 64 patterns":               slices.Repeat([]string{"a"}, 65),
	} {
		if _, err := CompileNames(patterns); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v; want %q", err, want)
		}
	}
}

func TestBearerPreview(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"bearer", []string{"Bearer oc_sk_123456789"}, "Bearer oc_…"},
		{"mixed case", []string{"bearer sk-tlp-123456789"}, "Bearer sk-…"},
		{"short", []string{"Bearer abc"}, "Bearer [redacted]"},
		{"missing key", []string{"Bearer "}, "[redacted]"},
		{"malformed", []string{"Bearer invalid token value"}, "Bearer [redacted]"},
		{"basic", []string{"Basic dXNlcjpwYXNzd29yZA=="}, "[redacted]"},
		{"duplicate", []string{"Bearer oc_sk_123456789", "Bearer oc_sk_987654321"}, "[redacted]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := debugBearerPreview(tc.values); got != tc.want {
				t.Fatalf("preview = %q; want %q", got, tc.want)
			}
		})
	}
}
