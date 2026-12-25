package responsesproviders

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatGPTDeviceLoginEventsAndPersistence(t *testing.T) {
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", t.TempDir())
	dc := &oauth.ChatGPTDeviceCode{VerificationURL: oauth.ChatGPTDeviceVerificationURL, UserCode: "ABCD-1234"}
	request := func(context.Context) (*oauth.ChatGPTDeviceCode, error) { return dc, nil }
	var emitted bool
	emit := func(event DeviceCodeEvent) error {
		emitted = true
		if event != (DeviceCodeEvent{VerificationURL: dc.VerificationURL, UserCode: dc.UserCode}) {
			t.Errorf("unexpected event: %+v", event)
		}
		return nil
	}
	authorize := func(_ context.Context, got *oauth.ChatGPTDeviceCode) (*oauth.ChatGPTCredentials, error) {
		if !emitted || got != dc || credentials.ChatGPTCredentialsExist() {
			t.Fatal("expected device event before authorization and save")
		}
		return &oauth.ChatGPTCredentials{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
	}
	must.NoErr(t, loginChatGPT(context.Background(), emit, nil, request, authorize, nil))
	stored, err := credentials.GetChatGPTCredentials()
	if err != nil || stored.AccessToken != "fixture-access" {
		t.Fatalf("expected saved credentials, got err=%v", err)
	}
}

func TestChatGPTDeviceLoginRefusesInvalidPayloadAndCancelledSave(t *testing.T) {
	for _, tc := range []struct {
		name, code, refresh string
		cancel              bool
	}{
		{"unsafe code", "ABCD\n1234", "fixture-refresh", false},
		{"invalid token", "ABCD-1234", "", false},
		{"cancelled before save", "ABCD-1234", "fixture-refresh", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TERM_LLM_CREDENTIALS_DIR", t.TempDir())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			request := func(context.Context) (*oauth.ChatGPTDeviceCode, error) {
				return &oauth.ChatGPTDeviceCode{VerificationURL: oauth.ChatGPTDeviceVerificationURL, UserCode: tc.code}, nil
			}
			emit := func(DeviceCodeEvent) error {
				if tc.name == "unsafe code" {
					t.Fatal("unsafe code emitted")
				}
				return nil
			}
			authorize := func(context.Context, *oauth.ChatGPTDeviceCode) (*oauth.ChatGPTCredentials, error) {
				if tc.cancel {
					cancel()
				}
				return &oauth.ChatGPTCredentials{AccessToken: "fixture-access", RefreshToken: tc.refresh, ExpiresAt: time.Now().Add(time.Hour).Unix()}, nil
			}
			err := loginChatGPT(ctx, emit, nil, request, authorize, nil)
			if err == nil || (tc.cancel && !errors.Is(err, context.Canceled)) || credentials.ChatGPTCredentialsExist() {
				t.Fatalf("expected failure without save, got err=%v", err)
			}
		})
	}
}

func TestChatGPTDeviceLoginDoesNotPollIfEventDeliveryFails(t *testing.T) {
	request := func(context.Context) (*oauth.ChatGPTDeviceCode, error) {
		return &oauth.ChatGPTDeviceCode{VerificationURL: oauth.ChatGPTDeviceVerificationURL, UserCode: "ABCD"}, nil
	}
	closed := errors.New("closed event stream")
	err := loginChatGPT(context.Background(), func(DeviceCodeEvent) error { return closed }, nil, request,
		func(context.Context, *oauth.ChatGPTDeviceCode) (*oauth.ChatGPTCredentials, error) {
			t.Fatal("polled OAuth after event delivery failed")
			return nil, nil
		}, nil)
	if !errors.Is(err, closed) {
		t.Fatalf("expected event delivery error, got %v", err)
	}
}

func TestChatGPTDeviceUnavailableFallsBackToBrowser(t *testing.T) {
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", t.TempDir())
	const authURL = "https://auth.openai.com/oauth/authorize"
	var emitted bool
	err := loginChatGPT(context.Background(), func(DeviceCodeEvent) error {
		t.Fatal("unexpected device event")
		return nil
	}, func(got string) error {
		if got != authURL || credentials.ChatGPTCredentialsExist() {
			t.Fatalf("unexpected URL or save before event: %q", got)
		}
		emitted = true
		return nil
	}, func(context.Context) (*oauth.ChatGPTDeviceCode, error) {
		return nil, oauth.ErrChatGPTDeviceCodeNotEnabled
	}, nil, func(_ context.Context, ready func(string) error) (*oauth.ChatGPTCredentials, error) {
		return &oauth.ChatGPTCredentials{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresAt: time.Now().Add(time.Hour).Unix()}, ready(authURL)
	})
	if err != nil || !emitted || !credentials.ChatGPTCredentialsExist() {
		t.Fatalf("expected browser event and credential save, err=%v", err)
	}
}
