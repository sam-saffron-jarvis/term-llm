package responsesproviders

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/credentials"
	"github.com/term-llm/term-llm/internal/oauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGrokDeviceLoginEventsAndPersistence(t *testing.T) {
	t.Setenv("TERM_LLM_CREDENTIALS_DIR", t.TempDir())
	oldClient, oldOutput := grokOAuthClient, grokAuthOutput
	t.Cleanup(func() { grokOAuthClient, grokAuthOutput = oldClient, oldOutput })
	var humanOutput bytes.Buffer
	grokAuthOutput = &humanOutput
	grokOAuthClient = &fakeGrokOAuthAPI{
		device: &oauth.GrokDeviceCode{
			DeviceCode: "fixture-device-secret", UserCode: "ABCD", VerificationURI: "https://accounts.x.ai/device",
			VerificationURIComplete: "https://accounts.x.ai/device?code=ABCD", ExpiresIn: 600, Interval: 5,
		},
		token:     &oauth.GrokTokenResponse{AccessToken: "fixture-access", RefreshToken: "fixture-refresh", ExpiresIn: 3600},
		accountID: "acct_1",
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	emit := func(event DeviceCodeEvent) error {
		calls++
		want := DeviceCodeEvent{VerificationURL: "https://accounts.x.ai/device", VerificationURLComplete: "https://accounts.x.ai/device?code=ABCD", UserCode: "ABCD", ExpiresIn: 600}
		if event != want || credentials.GrokCredentialsExist() {
			t.Fatalf("unexpected event or save before event: %+v", event)
		}
		return nil
	}
	if err := LoginGrokDevice(ctx, func(event DeviceCodeEvent) error { cancel(); return emit(event) }); !errors.Is(err, context.Canceled) || credentials.GrokCredentialsExist() {
		t.Fatalf("expected cancellation without credential save, got err=%v", err)
	}
	must.NoErr(t, LoginGrokDevice(context.Background(), emit))
	stored, err := credentials.GetGrokCredentials()
	if err != nil || stored.AccountID != "acct_1" || calls != 2 || humanOutput.Len() != 0 {
		t.Fatalf("expected credentials and events without human output, got err=%v events=%d output=%q", err, calls, humanOutput.String())
	}
}
