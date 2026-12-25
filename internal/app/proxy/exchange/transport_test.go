package exchange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestTransportClonesInjectsAndInvalidates401WithoutRetry(t *testing.T) {
	c, _, secret := signingFixture(t)
	var mints, upstreamCalls atomic.Int32
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"token_type":"Bearer","access_token":"tok-%d","expires_in":3600}`, mints.Add(1))
	}))
	defer idp.Close()
	c.TokenURL = idp.URL
	c.AllowedOrigin = "https://api.example.test"
	src, err := Compile(c, "json", secret)
	must.NoErr(t, err)
	src.client.Transport = idp.Client().Transport

	var status atomic.Int32
	status.Store(http.StatusOK)
	var seenAuth string
	base := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		seenAuth = req.Header.Get("Authorization")
		if len(req.Header.Values("Authorization")) != 1 {
			t.Errorf("expected single Authorization header, got %v", req.Header.Values("Authorization"))
		}
		if req.Trailer.Get("Authorization") != "" {
			t.Errorf("spoofed Authorization trailer survived: %v", req.Trailer)
		}
		return &http.Response{StatusCode: int(status.Load()), Header: http.Header{}, Body: http.NoBody}, nil
	})

	tr := &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://api.example.test/v1/items", nil)
	must.NoErr(t, err)
	req.Header["aUtHoRiZaTiOn"] = []string{"Bearer caller-spoof"}
	req.Trailer = http.Header{"aUtHoRiZaTiOn": {"Bearer trailer-spoof"}}

	resp, err := tr.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK || seenAuth != "Bearer tok-1" || !tr.Dispatched() {
		t.Fatalf("first round trip: resp=%v err=%v auth=%q dispatched=%v", resp, err, seenAuth, tr.Dispatched())
	}
	// Original request must not have been mutated.
	if got := req.Header["aUtHoRiZaTiOn"]; len(got) != 1 || got[0] != "Bearer caller-spoof" || req.Header.Get("Authorization") != "" {
		t.Fatalf("original request header was mutated: %v", req.Header)
	}
	if got := req.Trailer["aUtHoRiZaTiOn"]; len(got) != 1 || got[0] != "Bearer trailer-spoof" {
		t.Fatalf("original request trailer was mutated: %v", req.Trailer)
	}

	// Upstream 401 invalidates cached token without retrying.
	status.Store(http.StatusUnauthorized)
	resp, err = tr.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized || seenAuth != "Bearer tok-1" {
		t.Fatalf("401 round trip: resp=%v err=%v auth=%q", resp, err, seenAuth)
	}
	if upstreamCalls.Load() != 2 || mints.Load() != 1 || src.Status().Cached {
		t.Fatalf("expected no retry and invalidated cache: upstream=%d mints=%d cached=%v", upstreamCalls.Load(), mints.Load(), src.Status().Cached)
	}

	// Next request mints a fresh token.
	status.Store(http.StatusOK)
	resp, err = tr.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusOK || seenAuth != "Bearer tok-2" || mints.Load() != 2 {
		t.Fatalf("post-401 mint: resp=%v err=%v auth=%q mints=%d", resp, err, seenAuth, mints.Load())
	}
}

func TestTransportFailsClosedWithoutMinting(t *testing.T) {
	c, _, secret := signingFixture(t)
	var mints, upstreamCalls atomic.Int32
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mints.Add(1)
		fmt.Fprint(w, `{"token_type":"Bearer","access_token":"never-minted","expires_in":3600}`)
	}))
	defer idp.Close()
	c.TokenURL = idp.URL
	c.AllowedOrigin = "https://api.example.test"
	src, err := Compile(c, "json", secret)
	must.NoErr(t, err)
	src.client.Transport = idp.Client().Transport
	base := roundTripFunc(func(*http.Request) (*http.Response, error) {
		upstreamCalls.Add(1)
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})

	req := func(raw string, host string) *http.Request {
		r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, raw, nil)
		must.NoErr(t, err)
		if host != "" {
			r.Host = host
		}
		return r
	}
	userReq := req("https://api.example.test/v1", "")
	userReq.URL.User = url.User("attacker")

	for _, tc := range []struct {
		name string
		tr   *Transport
		req  *http.Request
	}{
		{"wrong header", &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "X-Api-Key"}, req("https://api.example.test/v1", "")},
		{"nil source", &Transport{Base: base, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}, req("https://api.example.test/v1", "")},
		{"http scheme", &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}, req("http://api.example.test/v1", "")},
		{"wrong origin", &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}, req("https://evil.example.test/v1", "")},
		{"mismatched route origin", &Transport{Base: base, Source: src, RouteOrigin: "https://other.example.test:443", Header: "Authorization"}, req("https://api.example.test/v1", "")},
		{"mismatched host header", &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}, req("https://api.example.test/v1", "evil.example.test")},
		{"userinfo in url", &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}, userReq},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.tr.RoundTrip(tc.req); !errors.Is(err, ErrUnavailable) || tc.tr.Dispatched() {
				t.Fatalf("expected ErrUnavailable without dispatch, got err=%v dispatched=%v", err, tc.tr.Dispatched())
			}
		})
	}
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	canceledReq := req("https://api.example.test/v1", "").WithContext(canceledCtx)
	tr := &Transport{Base: base, Source: src, RouteOrigin: "https://api.example.test:443", Header: "Authorization"}
	if _, err := tr.RoundTrip(canceledReq); !errors.Is(err, context.Canceled) || tr.Dispatched() {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if mints.Load() != 0 || upstreamCalls.Load() != 0 {
		t.Fatalf("fail-closed cases contacted IdP (%d) or upstream (%d)", mints.Load(), upstreamCalls.Load())
	}
}

func TestTransportHelpersRedactAndStripPlaceholder(t *testing.T) {
	fixed := http.Header{"Authorization": {""}, "X-Fixed": {"v1"}}
	out := OutboundHeaders(fixed, map[string]string{"X-Client": "alice"}, "Authorization")
	if out.Get("Authorization") != "" || out.Values("Authorization") != nil || out.Get("X-Fixed") != "v1" || out.Get("X-Client") != "alice" {
		t.Fatalf("unexpected outbound headers: %v", out)
	}
	if fixed.Values("Authorization") == nil {
		t.Fatal("OutboundHeaders mutated snapshot fixed headers")
	}
	tok := "ya29.abc/def+ghi="
	for _, sample := range []string{"raw " + tok, "path " + url.PathEscape(tok), "query " + url.QueryEscape(tok)} {
		got := RedactToken(sample, tok)
		if strings.Contains(got, "ya29") || !strings.Contains(got, "[redacted]") {
			t.Fatalf("token not redacted in %q -> %q", sample, got)
		}
	}
}
