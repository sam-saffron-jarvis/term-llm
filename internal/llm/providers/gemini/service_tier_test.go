package gemini

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

const tierAnswer = `data: {"candidates":[{"finishReason":"STOP","content":{"parts":[{"text":"ok"}]}}]}` + "\n\n"

func readAnswer(p *Provider, req core.Request) error {
	req.Messages = []core.Message{core.UserText("hi")}
	s, err := p.Stream(context.Background(), req)
	if err != nil {
		return err
	}
	defer s.Close()
	for {
		event, err := s.Recv()
		switch {
		case err == io.EOF:
			return nil
		case err != nil:
			return err
		case event.Err != nil:
			return event.Err
		}
	}
}

func TestServiceTierWire(t *testing.T) {
	for _, tc := range []struct {
		name, configured string
		req              core.Request
		gateway          bool
		want             any
	}{
		{name: "unset"},
		{name: "flex", configured: "flex", want: "flex"},
		{name: "priority", configured: "priority", want: "priority"},
		{name: "standard", configured: "standard", want: "standard"},
		{name: "fast alias", configured: "fast", want: "priority"},
		{name: "case and spaces", configured: " Flex ", want: "flex"},
		{name: "OpenAI auto", configured: "auto"},
		{name: "OpenAI default", configured: "default"},
		{name: "unknown is left for Google to reject", configured: "turbo", want: "turbo"},
		{name: "request replaces default", configured: "flex", req: core.Request{ServiceTier: "priority"}, want: "priority"},
		{name: "request clears default", configured: "flex", req: core.Request{ServiceTierSet: true}},
		{name: "request without default", req: core.Request{ServiceTier: "flex", ServiceTierSet: true}, want: "flex"},
		{name: "gateway", configured: "flex", req: core.Request{ServiceTier: "priority", ServiceTierSet: true}, gateway: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var wire map[string]any
			var header http.Header
			p := NewWithOptions("key", "gemini-4-hydrogen", Options{ServiceTier: tc.configured, Client: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				header = r.Header
				if err := json.NewDecoder(r.Body).Decode(&wire); err != nil {
					return nil, err
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(tierAnswer))}, nil
			})}})
			if tc.gateway {
				p = p.WithRequestConfig("gemini-4-hydrogen", "", nil, nil)
			}
			must.NoErr(t, readAnswer(p, tc.req))
			if got := wire["serviceTier"]; got != tc.want {
				t.Errorf("serviceTier = %v, want %v", got, tc.want)
			}
			wantTimeout := ""
			if tc.want == "flex" {
				wantTimeout = "900"
			}
			if got := header.Get("X-Server-Timeout"); got != wantTimeout {
				t.Errorf("X-Server-Timeout = %q, want %q", got, wantTimeout)
			}
		})
	}
}

// Google may hold a Flex request for 15 minutes, whether or not it sends the
// response headers first. Other requests still fail as soon as before.
func TestFlexWaitsInQueue(t *testing.T) {
	for _, tc := range []struct {
		name, tier                string
		beforeHeaders, beforeBody time.Duration
		gaveUp                    time.Duration // zero if it was answered
	}{
		{"flex queued before headers", "flex", 15 * time.Minute, 0, 0},
		{"flex queued after headers", "flex", 0, 15 * time.Minute, 0},
		{"flex never starts", "flex", time.Hour, 0, 16 * time.Minute},
		{"flex never answers", "flex", 0, time.Hour, 16 * time.Minute},
		{"standard before headers", "", 15 * time.Minute, 0, 2 * time.Minute},
		{"standard after headers", "", 0, 15 * time.Minute, 5 * time.Minute},
		{"priority before headers", "priority", 15 * time.Minute, 0, 2 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				defer time.Sleep(2 * time.Hour) // Lets the server finish.
				client := newStreamingHTTPClient()
				client.Transport.(*http.Transport).DialContext = func(context.Context, string, string) (net.Conn, error) {
					conn, server := net.Pipe()
					go func() {
						defer server.Close()
						req, err := http.ReadRequest(bufio.NewReader(server))
						if err != nil {
							return
						}
						_, _ = io.Copy(io.Discard, req.Body)
						time.Sleep(tc.beforeHeaders)
						_, _ = io.WriteString(server, "HTTP/1.1 200 OK\r\nConnection: close\r\n\r\n")
						time.Sleep(tc.beforeBody)
						_, _ = io.WriteString(server, tierAnswer)
					}()
					return conn, nil
				}
				p := NewWithOptions("key", "gemini-4-hydrogen", Options{BaseURL: "http://gemini.test/v1beta/models", Client: client, ServiceTier: tc.tier})
				started := time.Now()
				err := readAnswer(p, core.Request{})
				if tc.gaveUp == 0 {
					if err != nil {
						t.Errorf("queued request failed after %v: %v", time.Since(started), err)
					}
				} else if waited := time.Since(started); err == nil || waited != tc.gaveUp {
					t.Errorf("gave up after %v (%v), want %v", waited, err, tc.gaveUp)
				}
			})
		})
	}
}
