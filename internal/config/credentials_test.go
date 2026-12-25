package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// ResetCredentialCache clears memoized deferred credentials for tests.
// Production processes must restart to pick up rotated secrets.
func ResetCredentialCache() {
	credentialCacheMu.Lock()
	credentialCache = map[string]*credentialResolution{}
	credentialCacheMu.Unlock()
}

func TestCredentialRefResolvesLiteralEnvAndDeferredValues(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	t.Setenv("TERM_LLM_TEST_KEY", "env-key")

	if got, err := Cred("literal").Resolve(); err != nil || got != "literal" {
		t.Fatalf("literal = %q (err %v)", got, err)
	}
	if got, err := Cred("", "TERM_LLM_TEST_KEY").Resolve(); err != nil || got != "env-key" {
		t.Fatalf("env fallback = %q (err %v)", got, err)
	}
	if got, err := Cred("${TERM_LLM_TEST_KEY}").Resolve(); err != nil || got != "env-key" {
		t.Fatalf("env reference = %q (err %v)", got, err)
	}
	if got, err := Cred("$(printf deferred-key)").Resolve(); err != nil || got != "deferred-key" {
		t.Fatalf("command value = %q (err %v)", got, err)
	}

	secretFile := filepath.Join(t.TempDir(), "key.txt")
	must.NoErr(t, os.WriteFile(secretFile, []byte("file-key\n"), 0o600))
	if got, err := Cred("file://" + secretFile).Resolve(); err != nil || got != "file-key" {
		t.Fatalf("file value = %q (err %v)", got, err)
	}
}

func TestCredentialRefConfiguredDoesNotResolve(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	marker := filepath.Join(t.TempDir(), "resolved")
	ref := Cred("$(touch " + shellPath(marker) + "; printf secret)")

	if !ref.Configured() {
		t.Fatal("deferred credential should report as configured")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("Configured() must not execute the deferred command")
	}

	got, err := ref.Resolve()
	if err != nil || got != "secret" {
		t.Fatalf("Resolve() = %q (err %v)", got, err)
	}
	must.NoErr(t, must.ErrOf(os.Stat(marker)), "Resolve() should have executed the command")
}

func TestCredentialRefResolveIsMemoized(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	counter := filepath.Join(t.TempDir(), "count")
	ref := Cred("$(printf x >> " + shellPath(counter) + "; printf secret)")

	for i := 0; i < 3; i++ {
		if got, err := ref.Resolve(); err != nil || got != "secret" {
			t.Fatalf("Resolve() = %q (err %v)", got, err)
		}
	}

	data, err := os.ReadFile(counter)
	must.NoErr(t, err)
	if len(data) != 1 {
		t.Fatalf("deferred value resolved %d times, want 1", len(data))
	}
}

func TestCredentialRefConfiguredEnvSemantics(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	if Cred("").Configured() {
		t.Fatal("empty credential should not be configured")
	}
	if Cred("", "TERM_LLM_TEST_MISSING").Configured() {
		t.Fatal("credential with unset env fallback should not be configured")
	}
	if Cred("${TERM_LLM_TEST_MISSING}").Configured() {
		t.Fatal("reference to unset env var should not be configured")
	}

	t.Setenv("TERM_LLM_TEST_MISSING", "value")
	if !Cred("${TERM_LLM_TEST_MISSING}").Configured() {
		t.Fatal("reference to set env var should be configured")
	}
}

func TestResolveFirstCredentialPreservesPrecedence(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	primary := Cred("", "TERM_LLM_TEST_PRIMARY")
	secondary := Cred("secondary-key")

	got, err := ResolveFirstCredential(primary, secondary)
	if err != nil || got != "secondary-key" {
		t.Fatalf("cascade = %q (err %v), want secondary-key", got, err)
	}

	t.Setenv("TERM_LLM_TEST_PRIMARY", "primary-key")
	got, err = ResolveFirstCredential(Cred("", "TERM_LLM_TEST_PRIMARY"), secondary)
	if err != nil || got != "primary-key" {
		t.Fatalf("cascade = %q (err %v), want primary-key", got, err)
	}
}

func TestLoadConfigDoesNotResolveFeatureCredentials(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)

	dir := t.TempDir()
	marker := filepath.Join(dir, "resolved")
	configYAML := "default_provider: openai\n" +
		"image:\n  venice:\n    api_key: '$(touch " + shellPath(marker) + "; printf image-key)'\n" +
		"search:\n  brave:\n    api_key: '$(touch " + shellPath(marker) + "; printf search-key)'\n"
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(configYAML), 0o600))
	t.Setenv("XDG_CONFIG_HOME", dir)

	// The config lives at <XDG_CONFIG_HOME>/term-llm/config.yaml.
	must.NoErr(t, os.MkdirAll(filepath.Join(dir, "term-llm"), 0o755))
	must.NoErr(t, os.Rename(filepath.Join(dir, "config.yaml"), filepath.Join(dir, "term-llm", "config.yaml")))

	cfg, err := Load()
	must.NoErr(t, err, "Load")
	if !strings.HasPrefix(cfg.Image.Venice.APIKey, "$(") {
		t.Fatalf("test config was not loaded: image.venice.api_key = %q", cfg.Image.Venice.APIKey)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("loading config must not resolve image/search credentials")
	}

	if got, err := cfg.Image.VeniceKey().Resolve(); err != nil || got != "image-key" {
		t.Fatalf("image key = %q (err %v)", got, err)
	}
	must.NoErr(t, must.ErrOf(os.Stat(marker)), "image key resolution should have run the command")
}

func TestCredentialRefConfiguredIncludesEnvFallback(t *testing.T) {
	t.Setenv("TERM_LLM_PRIMARY", "")
	t.Setenv("TERM_LLM_FALLBACK", "fallback-key")
	for _, raw := range []string{"${TERM_LLM_PRIMARY}", "$TERM_LLM_PRIMARY"} {
		ref := Cred(raw, "TERM_LLM_FALLBACK")
		if !ref.Configured() {
			t.Fatalf("%s should include environment fallback", raw)
		}
		got, err := ResolveFirstCredential(ref, Cred("secondary-account"))
		if err != nil || got != "fallback-key" {
			t.Fatalf("cascade = %q, %v", got, err)
		}
	}
}

func TestCredentialRefRetriesFailedAndEmptyResolution(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprint(empty), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secret")
			if empty {
				must.NoErr(t, os.WriteFile(path, nil, 0o600))
			}
			ref := Cred("file://" + path)
			got, err := ref.Resolve()
			if got != "" || (!empty && err == nil) || (empty && err != nil) {
				t.Fatalf("first resolve = %q, %v", got, err)
			}
			must.NoErr(t, os.WriteFile(path, []byte("unlocked"), 0o600))
			if got, err := ref.Resolve(); err != nil || got != "unlocked" {
				t.Fatalf("retry = %q, %v", got, err)
			}
		})
	}
}

func TestCredentialRefConcurrentResolution(t *testing.T) {
	ResetCredentialCache()
	t.Cleanup(ResetCredentialCache)
	original := lookupSRV
	t.Cleanup(func() { lookupSRV = original })
	var calls atomic.Int32
	started := make(chan struct{}, 16)
	release := make(chan struct{})
	lookupSRV = func(_, _, _ string) (string, []*net.SRV, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return "", []*net.SRV{{Target: "example.test.", Port: 443}}, nil
	}
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := Cred("srv://_credential._tcp.example.test/key").Resolve()
			if err != nil || got != "https://example.test:443/key" {
				t.Errorf("Resolve = %q, %v", got, err)
			}
		}()
	}
	<-started
	close(release)
	wg.Wait()
	if got := calls.Load(); got != 1 {
		t.Fatalf("lookups = %d, want 1", got)
	}
}

func TestResolveFirstCredentialDoesNotHideErrors(t *testing.T) {
	ref := Cred("file://" + filepath.Join(t.TempDir(), "missing"))
	if got, err := ResolveFirstCredential(ref, Cred("different-account")); err == nil || got != "" {
		t.Fatalf("broken primary should fail, got %q, %v", got, err)
	}
}

func TestResolveDeferredMap(t *testing.T) {
	t.Setenv("TERM_LLM_MAP_SECRET", "resolved")
	path := filepath.Join(t.TempDir(), "secrets.yml")
	must.NoErr(t, os.WriteFile(path, []byte("token: file-secret\n"), 0o600))
	original := map[string]string{
		"literal": " $literal ", "bare": "$TERM_LLM_MAP_SECRET",
		"embedded": "Bearer ${TERM_LLM_MAP_SECRET}", "env": "${TERM_LLM_MAP_SECRET}",
		"file": "file://" + path + "#token",
	}
	resolved, err := ResolveDeferredMap(original)
	must.NoErr(t, err)
	if resolved["env"] != "resolved" || resolved["file"] != "file-secret" {
		t.Fatalf("resolved = %#v", resolved)
	}
	for _, key := range []string{"literal", "bare", "embedded"} {
		if resolved[key] != original[key] {
			t.Fatalf("literal %s changed", key)
		}
	}
	resolved["env"] = "changed"
	if original["env"] != "${TERM_LLM_MAP_SECRET}" {
		t.Fatal("resolution mutated original map")
	}
	_, err = ResolveDeferredMap(map[string]string{"Authorization": "file://" + path + "#missing"})
	if err == nil || !strings.Contains(err.Error(), "Authorization") {
		t.Fatalf("missing map error context: %v", err)
	}
}

func TestResolveDeferredMapRejectsEmptyReferences(t *testing.T) {
	t.Setenv("TERM_LLM_EMPTY_MAP", "")
	path := filepath.Join(t.TempDir(), "empty")
	must.NoErr(t, os.WriteFile(path, nil, 0o600))
	for _, value := range []string{"${TERM_LLM_EMPTY_MAP}", "file://" + path} {
		if _, err := ResolveDeferredMap(map[string]string{"Authorization": value}); err == nil || !strings.Contains(err.Error(), "Authorization") {
			t.Fatalf("empty explicit reference should fail with map key: %v", err)
		}
	}
	must.NoErr(t, must.ErrOf(ResolveDeferredMap(map[string]string{"OPTIONAL": ""})), "literal empty environment value must remain valid")
}

func TestResolveDeferredDefault(t *testing.T) {
	t.Setenv("TERM_LLM_DEF_SET", "from-env")
	t.Setenv("TERM_LLM_DEF_EMPTY", "")
	// Ensure TERM_LLM_DEF_UNSET is absent.
	must.NoErr(t, os.Unsetenv("TERM_LLM_DEF_UNSET"))

	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "set overrides default", in: "${TERM_LLM_DEF_SET:-fallback}", want: "from-env"},
		{name: "unset uses default", in: "${TERM_LLM_DEF_UNSET:-fallback}", want: "fallback"},
		{name: "empty uses default", in: "${TERM_LLM_DEF_EMPTY:-fallback}", want: "fallback"},
		{name: "default with colons and slashes", in: "${TERM_LLM_DEF_UNSET:-https://example.com:8443/mcp}", want: "https://example.com:8443/mcp"},
		{name: "explicit empty default", in: "${TERM_LLM_DEF_UNSET:-}", want: ""},
		{name: "multiple refs stay literal", in: "${TERM_LLM_DEF_SET} ${TERM_LLM_DEF_UNSET}", want: "${TERM_LLM_DEF_SET} ${TERM_LLM_DEF_UNSET}"},
		{name: "empty var name stays literal", in: "${:-fallback}", want: "${:-fallback}"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveDeferred(tc.in)
			if err != nil {
				t.Fatalf("ResolveDeferred(%q) error: %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ResolveDeferred(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}

	resolved, err := ResolveDeferredMap(map[string]string{
		"SET":       "${TERM_LLM_DEF_SET:-fallback}",
		"UNSET":     "${TERM_LLM_DEF_UNSET:-fallback}",
		"EMPTY":     "${TERM_LLM_DEF_EMPTY:-fallback}",
		"EMPTY_DEF": "${TERM_LLM_DEF_UNSET:-}",
		"MULTI_REF": "${TERM_LLM_DEF_SET} ${TERM_LLM_DEF_UNSET}",
	})
	must.NoErr(t, err, "ResolveDeferredMap error")
	if resolved["SET"] != "from-env" || resolved["UNSET"] != "fallback" || resolved["EMPTY"] != "fallback" || resolved["EMPTY_DEF"] != "" || resolved["MULTI_REF"] != "${TERM_LLM_DEF_SET} ${TERM_LLM_DEF_UNSET}" {
		t.Fatalf("resolved = %#v", resolved)
	}
}

func TestCredentialRefEmptyDeferredUsesEnvFallback(t *testing.T) {
	t.Setenv("TERM_LLM_EMPTY_FALLBACK", "env-key")
	path := filepath.Join(t.TempDir(), "empty")
	must.NoErr(t, os.WriteFile(path, nil, 0o600))
	if got, err := Cred("file://"+path, "TERM_LLM_EMPTY_FALLBACK").Resolve(); err != nil || got != "env-key" {
		t.Fatalf("empty deferred fallback = %q, %v", got, err)
	}
}

func TestCredentialRefPanicDoesNotLeavePendingLookup(t *testing.T) {
	original := lookupSRV
	t.Cleanup(func() { lookupSRV = original })
	ref := Cred("srv://_panic._tcp.example.test")
	lookupSRV = func(_, _, _ string) (string, []*net.SRV, error) { panic("resolver panic") }
	func() {
		defer func() {
			if recover() == nil {
				t.Error("expected resolver panic")
			}
		}()
		_, _ = ref.Resolve()
	}()
	lookupSRV = func(_, _, _ string) (string, []*net.SRV, error) {
		return "", []*net.SRV{{Target: "recovered.example.test.", Port: 443}}, nil
	}
	if got, err := ref.Resolve(); err != nil || got != "https://recovered.example.test:443" {
		t.Fatalf("retry after panic = %q, %v", got, err)
	}
}

func TestSecretsYAMLSharedByConfigAndMCP(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	configDir := filepath.Join(dir, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0o700))
	secretPath := filepath.Join(configDir, "secrets.yml")
	ref := "file://" + secretPath
	configYAML := fmt.Sprintf(`default_provider: openai
providers:
  openai:
    api_key: '%s#openai'
image:
  venice:
    api_key: '%s#venice'
search:
  provider: brave
  brave:
    api_key: '%s#brave'
serve:
  telegram:
    token: '%s#telegram'
`, ref, ref, ref, ref)
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(configYAML), 0o600))
	// Loading and inspecting availability work before secrets.yml even exists.
	cfg, err := Load()
	must.NoErr(t, err)
	if !cfg.Image.VeniceKey().Configured() || !cfg.Search.BraveKey().Configured() || !cfg.Serve.Telegram.TokenRef().Configured() {
		t.Fatal("file references should advertise configuration without reading the file")
	}
	secrets := "openai: sk-example\nvenice: venice-key\nbrave: brave-key\ntelegram: '123456:token'\ngithub: github-token\nmcp_authorization: 'Bearer mcp-token'\n"
	must.NoErr(t, os.WriteFile(secretPath, []byte(secrets), 0o600))
	provider := cfg.GetProviderConfig("openai")
	if provider == nil {
		t.Fatal("missing provider")
	}
	if err := provider.ResolveForInference(); err != nil || provider.ResolvedAPIKey != "sk-example" {
		t.Fatalf("provider key = %q, %v", provider.ResolvedAPIKey, err)
	}
	for want, cred := range map[string]CredentialRef{
		"venice-key": cfg.Image.VeniceKey(), "brave-key": cfg.Search.BraveKey(), "123456:token": cfg.Serve.Telegram.TokenRef(),
	} {
		if got, err := cred.Resolve(); err != nil || got != want {
			t.Fatalf("feature key = %q, %v; want %q", got, err, want)
		}
	}
	mcp, err := ResolveDeferredMap(map[string]string{"Authorization": ref + "#mcp_authorization", "GITHUB_PERSONAL_ACCESS_TOKEN": ref + "#github"})
	if err != nil || mcp["Authorization"] != "Bearer mcp-token" || mcp["GITHUB_PERSONAL_ACCESS_TOKEN"] != "github-token" {
		t.Fatalf("MCP secrets = %#v, %v", mcp, err)
	}
}

func shellPath(p string) string { return filepath.ToSlash(p) }
