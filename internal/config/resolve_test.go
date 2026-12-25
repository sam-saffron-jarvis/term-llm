package config

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProviderBaseURLResolvesSRVInPlace(t *testing.T) {
	// lookupSRV is package-global; keep this test sequential.
	original := lookupSRV
	t.Cleanup(func() { lookupSRV = original })
	lookupSRV = func(service, proto, name string) (string, []*net.SRV, error) {
		if service != "" || proto != "" || name != "_anthropic._tcp.example.test" {
			t.Fatalf("LookupSRV(%q, %q, %q)", service, proto, name)
		}
		return "", []*net.SRV{{Target: "gateway.example.test.", Port: 8443}}, nil
	}
	cfg := &ProviderConfig{BaseURL: "srv://_anthropic._tcp.example.test/anthropic"}
	must.NoErr(t, resolveProviderCredentials("custom", cfg), "resolveProviderCredentials")
	must.NoErr(t, cfg.ResolveForInference(), "ResolveForInference")
	if want := "https://gateway.example.test:8443/anthropic"; cfg.BaseURL != want {
		t.Fatalf("BaseURL = %q, want %q", cfg.BaseURL, want)
	}
	if cfg.ResolvedURL != "" {
		t.Fatalf("ResolvedURL = %q, want empty for base_url", cfg.ResolvedURL)
	}
}

func TestResolveCommand_TimesOutAndKillsProcessGroup(t *testing.T) {
	origTimeout := resolveExecTimeout
	origWaitDelay := resolveExecWaitDelay
	resolveExecTimeout = 50 * time.Millisecond
	resolveExecWaitDelay = 50 * time.Millisecond
	defer func() {
		resolveExecTimeout = origTimeout
		resolveExecWaitDelay = origWaitDelay
	}()

	start := time.Now()
	_, err := resolveCommand("sleep 2 & wait")
	if err == nil {
		t.Fatalf("expected timeout error")
	}
	if !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("error = %q, want timeout message", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("resolveCommand took %s after timeout, want under 500ms", elapsed)
	}
}

func TestResolveCommand_RejectsOversizedOutput(t *testing.T) {
	origLimit := resolveExecOutputLimit
	resolveExecOutputLimit = 32
	defer func() {
		resolveExecOutputLimit = origLimit
	}()

	_, err := resolveCommand("i=0; while [ $i -lt 200 ]; do printf x; i=$((i+1)); done")
	if err == nil {
		t.Fatalf("expected output limit error")
	}
	if !strings.Contains(err.Error(), "output exceeded 32 bytes") {
		t.Fatalf("error = %q, want output limit message", err)
	}
}

func TestResolveValue_FileContents(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "token.txt")
	must.NoErr(t, os.WriteFile(path, []byte("  secret-token\n"), 0o600), "write file")

	got, err := ResolveValue("file://" + path)
	must.NoErr(t, err, "ResolveValue(file) error")
	if got != "secret-token" {
		t.Fatalf("ResolveValue(file) = %q, want %q", got, "secret-token")
	}
}

func TestResolveValue_FileJSONFragment(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "creds.json")
	content := `{"access_token":"abc123","nested":{"value":"xyz"}}`
	must.NoErr(t, os.WriteFile(path, []byte(content), 0o600), "write file")

	got, err := ResolveValue("file://" + path + "#access_token")
	must.NoErr(t, err, "ResolveValue(file#access_token) error")
	if got != "abc123" {
		t.Fatalf("ResolveValue(file#access_token) = %q, want %q", got, "abc123")
	}

	got, err = ResolveValue("file://" + path + "#nested.value")
	must.NoErr(t, err, "ResolveValue(file#nested.value) error")
	if got != "xyz" {
		t.Fatalf("ResolveValue(file#nested.value) = %q, want %q", got, "xyz")
	}
}

func TestResolveValueFileYAMLFragment(t *testing.T) {
	for _, ext := range []string{".yml", ".yaml", ".YAML"} {
		t.Run(ext, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secrets"+ext)
			content := "# Private secrets\nopenai: 'sk-test'\nshared: &token quoted-secret\nnested:\n  token: *token\n  number: '012345'\n"
			must.NoErr(t, os.WriteFile(path, []byte(content), 0o600))
			for fragment, want := range map[string]string{"openai": "sk-test", "nested.token": "quoted-secret", "nested.number": "012345"} {
				got, err := ResolveValue("file://" + path + "#" + fragment)
				if err != nil || got != want {
					t.Fatalf("%s = %q, %v; want %q", fragment, got, err, want)
				}
			}
			got, err := ResolveValue("file://" + path)
			if err != nil || got != strings.TrimSpace(content) {
				t.Fatalf("whole file = %q, %v", got, err)
			}
		})
	}
}

func TestResolveValueFileYAMLErrors(t *testing.T) {
	for _, tc := range []struct{ name, content, fragment string }{
		{"syntax", "token: [", "token"},
		{"duplicate", "token: one\ntoken: two", "token"},
		{"missing", "token: one", "missing"},
		{"non-mapping", "token: one", "token.nested"},
		{"empty-path", "token: one", "token..nested"},
		{"multiple-documents", "token: one\n---\ntoken: two", "token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "secrets.yml")
			must.NoErr(t, os.WriteFile(path, []byte(tc.content), 0o600))
			if _, err := ResolveValue("file://" + path + "#" + tc.fragment); err == nil {
				t.Fatal("expected fragment resolution error")
			}
		})
	}
}

func TestResolveValueFileNullFragment(t *testing.T) {
	for _, tc := range []struct{ name, content string }{
		{"null.json", `{"token":null}`},
		{"null.yml", "token: null"},
		{"empty.yaml", "token:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), tc.name)
			must.NoErr(t, os.WriteFile(path, []byte(tc.content), 0o600))
			ref := Cred("file://" + path + "#token")
			if got, err := ref.Resolve(); err == nil || got != "" || !strings.Contains(err.Error(), "is null") {
				t.Fatalf("null fragment = %q, %v", got, err)
			}
			// JSON is valid YAML too. Repairing the source must work without reset.
			must.NoErr(t, os.WriteFile(path, []byte(`{"token":"repaired"}`), 0o600))
			if got, err := ref.Resolve(); err != nil || got != "repaired" {
				t.Fatalf("repaired fragment = %q, %v", got, err)
			}
		})
	}
}

func TestResolveValueFileYAMLScalarAndMixedKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "secrets.yml")
	must.NoErr(t, os.WriteFile(path, []byte("123: ignored\nport: 8080\nenabled: true\ntoken: quoted-token\n"), 0o600))
	for field, want := range map[string]string{"port": "8080", "enabled": "true", "token": "quoted-token"} {
		if got, err := ResolveValue("file://" + path + "#" + field); err != nil || got != want {
			t.Fatalf("%s = %q, %v", field, got, err)
		}
	}
}
