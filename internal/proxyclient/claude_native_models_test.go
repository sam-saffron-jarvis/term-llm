package proxyclient

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/mitmca"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const claudeNativeModelFixturePlaceholder = "sk-ant-oat01-tlv2-test"

func TestClaudeNativeModelTransportRejectsMalformedRequests(t *testing.T) {
	// No underlying transport: these cases must fail before any I/O.
	transport := &claudeNativeModelTransport{}
	if _, err := transport.RoundTrip(nil); err == nil {
		t.Fatal("accepted nil request")
	}
	body := &claudeNativeModelTestBody{Reader: strings.NewReader("unexpected body")}
	for _, tc := range []struct {
		name   string
		mutate func(*http.Request)
	}{
		{"nil URL", func(r *http.Request) { r.URL = nil }},
		{"empty method", func(r *http.Request) { r.Method = "" }},
		{"non-GET", func(r *http.Request) { r.Method = http.MethodPost }},
		{"body", func(r *http.Request) { r.Body = body }},
		{"content length", func(r *http.Request) { r.ContentLength = 1 }},
		{"transfer encoding", func(r *http.Request) { r.TransferEncoding = []string{"chunked"} }},
		{"explicit request URI", func(r *http.Request) { r.RequestURI = "/v1/messages" }},
		{"host override", func(r *http.Request) { r.Host = "other.example" }},
		{"opaque URL", func(r *http.Request) { r.URL.Opaque = "//other.example/v1/models" }},
		{"escaped path", func(r *http.Request) { r.URL.RawPath = "/v1/%6dodels" }},
		{"invalid raw path", func(r *http.Request) { r.URL.RawPath = "/%zz" }},
		{"fragment", func(r *http.Request) { r.URL.Fragment = "models" }},
		{"query space", func(r *http.Request) { r.URL.RawQuery = "after_id=two words" }},
		{"query injection", func(r *http.Request) { r.URL.RawQuery = "after_id=one\r\nX-Injected: yes" }},
		{"bad query escape", func(r *http.Request) { r.URL.RawQuery = "after_id=%zz" }},
		{"missing version", func(r *http.Request) { r.Header.Del("Anthropic-Version") }},
		{"blank version", func(r *http.Request) { r.Header.Set("Anthropic-Version", " \t") }},
		{"duplicate version", func(r *http.Request) { r.Header.Add("Anthropic-Version", "2023-06-01") }},
		{"invalid version", func(r *http.Request) { r.Header.Set("Anthropic-Version", "2023-06-01\r\nX-Injected: yes") }},
		{"invalid agent", func(r *http.Request) { r.Header.Set("User-Agent", "fixture\x00") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := newClaudeNativeModelFixtureRequest(t)
			tc.mutate(req)
			if _, err := transport.RoundTrip(req); err == nil {
				t.Fatal("accepted malformed model request")
			}
		})
	}
	if !body.closed {
		t.Error("rejected request body was not closed")
	}
}

type claudeNativeModelTestBody struct {
	io.Reader
	closed bool
}

func (b *claudeNativeModelTestBody) Close() error {
	b.closed = true
	return nil
}

func TestClaudeNativeModelClientHTTPSProxy(t *testing.T) {
	outerCA, outerRoots := newClaudeNativeModelFixtureCA(t, "outer proxy")
	innerCA, innerRoots := newClaudeNativeModelFixtureCA(t, "inner tunnel")
	for _, tc := range []struct {
		name             string
		outerRoots       *x509.CertPool
		innerSigner      *mitmca.Authority
		wantConnectCalls int32
		wantModelCalls   int32
	}{
		{"separate roots", outerRoots, innerCA, 1, 1},
		{"outer rejects tunnel CA trust", innerRoots, innerCA, 0, 0},
		{"inner rejects outer CA leaf", outerRoots, outerCA, 1, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			innerCert, err := tc.innerSigner.Leaf(claudeNativeAPIHost)
			must.NoErr(t, err)
			var connectCalls, modelCalls atomic.Int32
			proxy := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				connectCalls.Add(1)
				handleClaudeNativeModelFixtureConnect(t, w, r, innerCert, &modelCalls)
			}))
			defer proxy.Close()
			host, _, err := net.SplitHostPort(proxy.Listener.Addr().String())
			must.NoErr(t, err)
			outerCert, err := outerCA.Leaf(host)
			must.NoErr(t, err)
			proxy.TLS = &tls.Config{Certificates: []tls.Certificate{outerCert}}
			proxy.Config.ErrorLog = log.New(io.Discard, "", 0)
			proxy.StartTLS()
			proxyURL, err := url.Parse(proxy.URL)
			must.NoErr(t, err)
			client := newClaudeNativeModelClient(proxyURL, "claude-fixture", claudeNativeTestToken, innerRoots, tc.outerRoots, claudeNativeModelFixturePlaceholder)
			defer client.CloseIdleConnections()
			if _, ok := client.Transport.(interface{ Clone() *http.Transport }); ok {
				t.Fatal("scoped transport exposes the raw transport through Clone")
			}
			resp, err := client.Do(newClaudeNativeModelFixtureRequest(t))
			if resp != nil {
				defer resp.Body.Close()
			}
			if tc.wantModelCalls == 1 {
				if err != nil || resp.StatusCode != http.StatusOK {
					t.Fatalf("catalog response = %v, err = %v", resp, err)
				}
			} else if err == nil || !strings.HasSuffix(err.Error(), "Claude proxy model catalog request failed") {
				t.Fatalf("expected redacted TLS failure, got %v", err)
			}
			if got := connectCalls.Load(); got != tc.wantConnectCalls {
				t.Errorf("CONNECT calls = %d, want %d", got, tc.wantConnectCalls)
			}
			if got := modelCalls.Load(); got != tc.wantModelCalls {
				t.Errorf("model calls = %d, want %d", got, tc.wantModelCalls)
			}
		})
	}
}

func newClaudeNativeModelFixtureCA(t *testing.T, name string) (*mitmca.Authority, *x509.CertPool) {
	t.Helper()
	ca, err := mitmca.New(name)
	must.NoErr(t, err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(ca.CertPEM()) {
		t.Fatal("could not load fixture CA")
	}
	return ca, roots
}

func newClaudeNativeModelFixtureRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.anthropic.com/v1/models?after_id=model%2Bfixture", nil)
	must.NoErr(t, err)
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("User-Agent", "claude-fixture")
	for _, key := range []string{"Authorization", "Proxy-Authorization", "Cookie", "X-Api-Key", "X-Term-Llm-Proxy-App"} {
		req.Header.Set(key, "must-not-forward")
	}
	return req
}

func handleClaudeNativeModelFixtureConnect(t *testing.T, w http.ResponseWriter, r *http.Request, cert tls.Certificate, modelCalls *atomic.Int32) {
	t.Helper()
	wantProxyAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("claude-fixture:"+claudeNativeTestToken))
	if r.TLS == nil || r.Method != http.MethodConnect || r.Host != claudeNativeAPIHost+":443" ||
		r.Header.Get("Proxy-Authorization") != wantProxyAuth || r.Header.Get("Authorization") != "" {
		t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		t.Error(err)
		return
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Error(err)
		return
	}
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		t.Error(err)
		return
	}
	if err := rw.Flush(); err != nil {
		t.Error(err)
		return
	}
	inner := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12})
	if err := inner.Handshake(); err != nil {
		return // The wrong inner root test deliberately aborts the handshake.
	}
	req, err := http.ReadRequest(bufio.NewReader(inner))
	if err != nil {
		t.Error(err)
		return
	}
	defer req.Body.Close()
	modelCalls.Add(1)
	if req.Method != http.MethodGet || req.Host != claudeNativeAPIHost || req.RequestURI != "/v1/models?after_id=model%2Bfixture" {
		t.Errorf("unexpected inner request: %s %s %s", req.Method, req.Host, req.RequestURI)
	}
	for key, want := range map[string]string{
		"Accept":               "application/json",
		"Anthropic-Version":    "2023-06-01",
		"User-Agent":           "claude-fixture",
		"Authorization":        "Bearer " + claudeNativeModelFixturePlaceholder,
		"X-Term-Llm-Proxy-App": "term-llm",
		"Proxy-Authorization":  "",
		"Cookie":               "",
		"X-Api-Key":            "",
	} {
		if got := req.Header.Get(key); got != want {
			t.Errorf("inner %s = %q, want %q", key, got, want)
		}
	}
	if _, err := io.WriteString(inner, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\n{}"); err != nil {
		t.Error(err)
	}
}
