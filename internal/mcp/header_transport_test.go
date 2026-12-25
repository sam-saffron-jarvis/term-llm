package mcp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCreateHTTPTransport_RedirectCredentials(t *testing.T) {
	// Treat every configured header as potentially secret, not just the ones
	// net/http knows to strip. Include noncanonical names and caller-supplied
	// copies to cover both transport injection and redirect header inheritance.
	headers := map[string]string{
		"authorization":       "Bearer secret",
		"Proxy-Authorization": "Basic secret",
		"Cookie":              "session=secret",
		"x-api-key":           "api-secret",
		"X-Custom-Secret":     "custom-secret",
	}
	// GET covers SSE connection/reconnection requests; POST and DELETE cover
	// streamable RPC and session shutdown through the same SDK HTTP client.
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		for _, destination := range []string{"same origin", "cross origin", "HTTPS downgrade"} {
			t.Run(method+"/"+destination, func(t *testing.T) {
				initial := make(chan http.Header, 1)
				final := make(chan http.Header, 1)
				finish := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					final <- r.Header.Clone()
					if r.Method != method {
						t.Errorf("redirect method = %s, want %s", r.Method, method)
					}
					if method == http.MethodGet {
						w.Header().Set("Content-Type", "text/event-stream")
					}
					w.WriteHeader(http.StatusOK)
				})
				target := httptest.NewServer(finish)
				defer target.Close()
				redirectURL := target.URL + "/redirected"
				originHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/redirected" {
						finish.ServeHTTP(w, r)
						return
					}
					initial <- r.Header.Clone()
					http.Redirect(w, r, redirectURL, http.StatusTemporaryRedirect)
				})
				var origin *httptest.Server
				if destination == "HTTPS downgrade" {
					origin = httptest.NewTLSServer(originHandler)
				} else {
					origin = httptest.NewServer(originHandler)
				}
				defer origin.Close()
				if destination == "same origin" {
					redirectURL = origin.URL + "/redirected"
				}

				client := NewClient("redirect-test", ServerConfig{
					URL: origin.URL + "/mcp", Headers: headers,
					OAuth: &OAuthConfig{Disabled: true},
				})
				transport, err := client.createHTTPTransport()
				must.NoErr(t, err)
				httpClient := transport.(*sdkmcp.StreamableClientTransport).HTTPClient
				// Outermost layer is limitedBodyTransport; unwrap to reach headerTransport.
				lbt := httpClient.Transport.(*limitedBodyTransport)
				wrapped := lbt.base.(*headerTransport)
				base := wrapped.base.(*http.Transport)
				defer base.CloseIdleConnections()
				if destination == "HTTPS downgrade" {
					base.TLSClientConfig = origin.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
				}
				req, err := http.NewRequestWithContext(t.Context(), method, client.config.URL, strings.NewReader("{}"))
				must.NoErr(t, err)
				for name, value := range headers {
					req.Header.Set(name, value)
				}
				req.Header.Set("X-Request-ID", "public-id")
				if method == http.MethodGet {
					req.Header.Set("Accept", "text/event-stream")
				}
				resp, err := httpClient.Do(req)
				must.NoErr(t, err)
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				first := <-initial
				for name, want := range headers {
					if got := first.Get(name); got != want {
						t.Errorf("initial %s = %q, want %q", name, got, want)
					}
				}
				got := <-final
				for name, value := range headers {
					want := ""
					if destination == "same origin" {
						want = value
					}
					if got.Get(name) != want {
						t.Errorf("redirected %s = %q, want %q", name, got.Get(name), want)
					}
				}
				if got.Get("X-Request-ID") != "public-id" {
					t.Error("redirect lost unrelated request header")
				}
			})
		}
	}
}

func TestHeaderTransport_OriginBoundary(t *testing.T) {
	for _, tt := range []struct {
		name string
		url  string
		want string
	}{
		{name: "same origin alternate endpoint", url: "https://example.com/messages?session=1", want: "configured-secret"},
		{name: "case insensitive host", url: "https://EXAMPLE.COM/messages", want: "configured-secret"},
		{name: "same host downgrade", url: "http://example.com/mcp"},
		{name: "different port", url: "https://example.com:8443/mcp"},
		{name: "subdomain", url: "https://other.example.com/mcp"},
		{name: "different host", url: "https://other.example/mcp"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var observed http.Header
			transport, err := newHeaderTransport(roundTripFunc(func(req *http.Request) (*http.Response, error) {
				observed = req.Header.Clone()
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			}), map[string]string{"x-secret": "configured-secret"}, "https://example.com/mcp")
			must.NoErr(t, err)
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, tt.url, nil)
			must.NoErr(t, err)
			// Start directly at the alternate endpoint, without a redirect, as
			// an SSE endpoint announcement or reconnect could do.
			req.Header.Set("X-Secret", "caller-secret")
			req.Header.Set("Accept", "text/event-stream")
			resp, err := transport.RoundTrip(req)
			must.NoErr(t, err)
			resp.Body.Close()
			if got := observed.Get("X-Secret"); got != tt.want {
				t.Errorf("secret header = %q, want %q", got, tt.want)
			}
			if got := observed.Get("Accept"); got != "text/event-stream" {
				t.Errorf("Accept = %q, want text/event-stream", got)
			}
			if got := req.Header.Get("X-Secret"); got != "caller-secret" {
				t.Errorf("original request header mutated to %q", got)
			}
		})
	}
}

func TestHeaderTransportLoopbackHost(t *testing.T) {
	const authority = "bridge.example:8443"
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == authority || r.Header.Get("Authorization") != "" {
			t.Error("cross-origin redirect inherited tunnel headers")
		}
	}))
	defer target.Close()
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != authority || r.Header.Get("Authorization") != "Bearer test" {
			t.Errorf("missing tunnel headers; received Host %q", r.Host)
		}
		http.Redirect(w, r, target.URL, http.StatusTemporaryRedirect)
	}))
	defer tunnel.Close()
	tr, err := newHeaderTransport(http.DefaultTransport, map[string]string{"hOsT": authority, "Authorization": "Bearer test"}, tunnel.URL)
	must.NoErr(t, err)
	resp, err := (&http.Client{Transport: tr}).Get(tunnel.URL)
	must.NoErr(t, err)
	resp.Body.Close()
}

func TestHeaderTransportRejectsUnsafeHost(t *testing.T) {
	for _, host := range []string{"", "bridge.example:", "bridge.example:0", "bridge.example:99999", "https://bridge.example", "user@bridge.example", "bridge.example/path", "bridge.example\r\nX: injected"} {
		if _, err := newHeaderTransport(http.DefaultTransport, map[string]string{"Host": host}, "http://127.0.0.1:8080"); err == nil {
			t.Errorf("accepted Host %q", host)
		}
	}
	if _, err := newHeaderTransport(http.DefaultTransport, map[string]string{"Host": "other.example"}, "https://remote.example/mcp"); err == nil {
		t.Error("accepted virtual Host on a non-loopback endpoint")
	}
}

func TestLoopbackHeaderTransportSnapshotsAndStripsHeaders(t *testing.T) {
	var observed *http.Request
	headers := map[string]string{"Host": "bridge.example", "X-Secret": "private"}
	tr, err := newHeaderTransport(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		observed = r
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	}), headers, "http://localhost:8082/mcp/docs/")
	must.NoErr(t, err)
	headers["Host"] = "changed.example"
	req, _ := http.NewRequest(http.MethodGet, "http://localhost:8082/mcp/docs/", nil)
	req.Header = nil
	if _, err := tr.RoundTrip(req); err != nil || observed.Host != "bridge.example" || observed.Header.Get("X-Secret") != "private" {
		t.Fatalf("invalid tunnel request: %v", err)
	}
	req.URL.Host = "other.example"
	req.Header = http.Header{"x-secret": {"private"}, "hOST": {"bridge.example"}}
	if _, err := tr.RoundTrip(req); err != nil || len(observed.Header) != 0 || observed.Host != req.URL.Host {
		t.Fatalf("inherited tunnel headers on another origin: %v", err)
	}
}
