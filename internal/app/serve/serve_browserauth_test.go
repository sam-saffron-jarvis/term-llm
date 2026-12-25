package serve

import (
	"os"
	"path/filepath"
	"testing"

	"net/http"

	"github.com/term-llm/term-llm/internal/app/serve/browserauth"
	"github.com/term-llm/term-llm/internal/app/serve/hubhost"
	"github.com/term-llm/term-llm/internal/testutil/must"

	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/passkeyauth"
)

func configureTestPasskeyHub(t *testing.T, s *testPasskeyHub, base string) *testPasskeyHub {
	t.Helper()
	raw := "http://localhost:8090" + base + "/"
	endpoint, err := passkeyauth.ParseEndpoint(passkeyauth.EndpointOptions{PublicURL: raw, BasePath: base, BasePathExplicit: true})
	must.NoErr(t, err)
	authDir := filepath.Join(t.TempDir(), "auth")
	must.NoErr(t, os.Mkdir(authDir, 0o700))
	store, err := passkeyauth.OpenStore(passkeyauth.StoreOptions{
		Path:      filepath.Join(authDir, "auth.json"),
		RPID:      endpoint.RPID,
		UserName:  browserauth.HubUserName,
		WriteFile: os.WriteFile,
	})
	must.NoErr(t, err)
	sessions, err := passkeyauth.OpenSessions(passkeyauth.SessionsOptions{
		Path:            filepath.Join(authDir, "sessions.json"),
		RPID:            endpoint.RPID,
		UserID:          store.User().ID,
		ValidCredential: func(string) bool { return true },
		WriteFile:       os.WriteFile,
	})
	must.NoErr(t, err)
	t.Cleanup(func() { _ = sessions.Close() })
	bootstrap, err := passkeyauth.NewGrants(passkeyauth.GrantBootstrap, []byte("abcdefghijklmnopqrst"), nil, nil)
	must.NoErr(t, err)
	recovery, _ := passkeyauth.NewGrants(passkeyauth.GrantRecovery, nil, nil, nil)
	runtime, err := browserauth.NewRuntime(endpoint, store, sessions, bootstrap, recovery, nil, browserauth.HubRPDisplayName)
	must.NoErr(t, err)
	s.basePath = base
	s.passkey = runtime
	return s
}

func newTestPasskeyHub(t *testing.T, base string) *testPasskeyHub {
	return configureTestPasskeyHub(t, &testPasskeyHub{}, base)
}

// testPasskeyHub keeps the shared auth state available to the Web/native boundary tests.
type testPasskeyHub struct {
	passkey         *browserauth.Runtime
	basePath, token string
}

func (s *testPasskeyHub) handler() http.Handler {
	return hubhost.NewServer(hub.NewRegistry(), nil, hubhost.HandlerOptions{RequireAuth: true, AuthMode: "passkey", Token: s.token, BasePath: s.basePath, Passkey: s.passkey}).Handler()
}
