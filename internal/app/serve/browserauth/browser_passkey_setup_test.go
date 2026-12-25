package browserauth

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/passkeyauth"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBrowserPasskeyStartupFailureReleasesLocks(t *testing.T) {
	endpoint, err := passkeyauth.ParseEndpoint(passkeyauth.EndpointOptions{PublicURL: "http://localhost/ui/"})
	must.NoErr(t, err)
	var stderr bytes.Buffer
	authFile := filepath.Join(t.TempDir(), "auth", "auth.json")
	failure := errors.New("bootstrap unavailable")
	opts := Options{UserName: "Web operator", Bootstrap: func(bool) ([]byte, string, error) { return nil, "", failure }}
	for i := 0; i < 2; i++ {
		_, _, _, err := Open(&stderr, endpoint, authFile, opts)
		if !errors.Is(err, failure) {
			t.Fatalf("attempt %d: %v", i, err)
		}
	}
}

func TestBrowserPasskeySessionLifetimes(t *testing.T) {
	endpoint, err := passkeyauth.ParseEndpoint(passkeyauth.EndpointOptions{PublicURL: "http://localhost/ui/"})
	must.NoErr(t, err)
	var stderr bytes.Buffer
	authFile := filepath.Join(t.TempDir(), "auth", "auth.json")
	opts := Options{
		UserName:         "Web operator",
		SessionLifetimes: passkeyauth.SessionLifetimes{Idle: 720 * time.Hour},
		Bootstrap:        func(bool) ([]byte, string, error) { return nil, "", nil },
		Recovery:         func(bool) ([]byte, error) { return nil, nil },
	}
	if _, _, _, err := Open(&stderr, endpoint, authFile, opts); err == nil {
		t.Fatal("accepted idle longer than default maximum age")
	}
	if _, err := os.Stat(filepath.Dir(authFile)); !os.IsNotExist(err) {
		t.Fatalf("invalid lifetimes should leave auth directory untouched: %v", err)
	}
	opts.SessionLifetimes.Absolute = 2160 * time.Hour
	runtime, _, cleanup, err := Open(&stderr, endpoint, authFile, opts)
	must.NoErr(t, err)
	defer cleanup()
	if got := runtime.Sessions.Lifetimes(); got != opts.SessionLifetimes {
		t.Fatalf("session lifetimes = %+v, want %+v", got, opts.SessionLifetimes)
	}
}
