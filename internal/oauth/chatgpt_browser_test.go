package oauth

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatGPTBrowserHandoffReusesPKCEAndState(t *testing.T) {
	listener := chatGPTTestListener(t)
	var challenge string
	stubChatGPTTokenTransport(t, func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		if verifier := req.Form.Get("code_verifier"); verifier == "" || generateCodeChallenge(verifier) != challenge || req.Form.Get("code") != "authorized" || req.Form.Get("redirect_uri") != ChatGPTRedirectURI {
			t.Error("token request does not match announced authorization URL")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"access_token":"fixture-token","refresh_token":"fixture-refresh","expires_in":3600}`))}, nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	creds, err := authenticateChatGPTWithListener(ctx, listener, func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		challenge = u.Query().Get("code_challenge")
		state := u.Query().Get("state")
		if state == "" || challenge == "" || u.Query().Get("code_challenge_method") != "S256" {
			t.Fatal("missing PKCE or state")
		}
		callback := "http://" + listener.Addr().String() + "/auth/callback?"
		for _, attempt := range []struct {
			state, code string
			status      int
		}{{"wrong", "rejected", 400}, {state, "authorized", 200}} {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback+url.Values{"state": {attempt.state}, "code": {attempt.code}}.Encode(), nil)
			if err != nil {
				return err
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return err
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != attempt.status {
				t.Errorf("callback status = %d, want %d", resp.StatusCode, attempt.status)
			}
		}
		return nil
	})
	if err != nil || creds.AccessToken != "fixture-token" {
		t.Fatalf("expected authorization success, got %v", err)
	}
	assertChatGPTListenerClosed(t, listener)
}

func TestChatGPTBrowserHandoffCleansUpOnCancellationOrEmitError(t *testing.T) {
	for _, failure := range []error{context.Canceled, errors.New("output closed")} {
		t.Run(failure.Error(), func(t *testing.T) {
			listener := chatGPTTestListener(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, err := authenticateChatGPTWithListener(ctx, listener, func(string) error {
				if errors.Is(failure, context.Canceled) {
					cancel()
					return nil
				}
				return failure
			})
			if !errors.Is(err, failure) {
				t.Fatalf("expected %v, got %v", failure, err)
			}
			assertChatGPTListenerClosed(t, listener)
		})
	}
}

func chatGPTTestListener(t *testing.T) net.Listener {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	must.NoErr(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}

func assertChatGPTListenerClosed(t *testing.T, listener net.Listener) {
	t.Helper()
	conn, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err == nil {
		_ = conn.Close()
		t.Fatal("callback listener still accepts connections")
	}
}

func stubChatGPTTokenTransport(t *testing.T, transport roundTripFunc) {
	t.Helper()
	oldClient := oauthHTTPClient
	oauthHTTPClient = &http.Client{Transport: transport}
	t.Cleanup(func() { oauthHTTPClient = oldClient })
}

func TestChatGPTBrowserCancellationReachesTokenExchange(t *testing.T) {
	listener := chatGPTTestListener(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var exchanged bool
	stubChatGPTTokenTransport(t, func(req *http.Request) (*http.Response, error) {
		exchanged = true
		assertChatGPTListenerClosed(t, listener)
		cancel()
		return nil, req.Context().Err()
	})
	_, err := authenticateChatGPTWithListener(ctx, listener, func(authURL string) error {
		u, err := url.Parse(authURL)
		if err != nil {
			return err
		}
		query := url.Values{"state": {u.Query().Get("state")}, "code": {"authorized"}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.Addr().String()+"/auth/callback?"+query.Encode(), nil)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	})
	if !exchanged || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation during token exchange, exchanged=%v err=%v", exchanged, err)
	}
}
