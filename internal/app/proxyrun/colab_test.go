package proxyrun

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/proxyclient"
)

func TestValidateColabArgs(t *testing.T) {
	for _, allowed := range [][]string{
		{"usage"},
		{"sessions"},
		{"new", "--gpu", "T4"},
		{"exec", "-s", "s1", "-f", "script.py"},
		{"stop", "-s", "s1"},
		{"--help"},
		{"exec", "-s", "s1", "--", "--auth", "ok"},
	} {
		if err := ValidateColabArgs(allowed); err != nil {
			t.Errorf("ValidateColabArgs(%v) unexpected error: %v", allowed, err)
		}
	}
	for _, blocked := range [][]string{
		{"-c", "/tmp/oauth.json", "usage"},
		{"-c/tmp/oauth.json", "usage"},
		{"--client-oauth-config", "/tmp/oauth.json", "usage"},
		{"--client-oauth-config=/tmp/oauth.json", "usage"},
		{"--auth", "adc", "usage"},
		{"--auth=oauth2", "usage"},
		{"--logtostderr", "usage"},
		{"--colab-domain=https://evil.example", "usage"},
		{"--api-domain", "https://evil.example", "usage"},
		{"drivemount"},
		{"--", "logout"},
		{"ssh"},
		{"--public-api", "sessions"},
		{"--config", "/tmp/s.json", "drivemount"},
		{"auth"},
		{"whoami"},
		{"login"},
		{"logout"},
		{"update"},
		{"pay"},
	} {
		if err := ValidateColabArgs(blocked); err == nil {
			t.Errorf("ValidateColabArgs(%v) expected error", blocked)
		}
	}
}

func TestColabProxyURLAndTokenValidation(t *testing.T) {
	for _, goodURL := range []string{
		"https://proxy.example.com/colab",
		"https://proxy.example.com/colab/",
		"http://127.0.0.1:8082/colab",
		"http://localhost:8082/colab",
	} {
		if _, err := proxyclient.ValidateColabProxyURL(goodURL); err != nil {
			t.Errorf("ValidateColabProxyURL(%q): %v", goodURL, err)
		}
	}
	for _, badURL := range []string{
		"",
		"http://proxy.example.com/colab",
		"https://proxy.example.com",
		"https://proxy.example.com/",
		"https://user:pass@proxy.example.com/colab",
		"https://proxy.example.com/colab?a=1",
		"https://proxy.example.com/colab#frag",
	} {
		if _, err := proxyclient.ValidateColabProxyURL(badURL); err == nil {
			t.Errorf("ValidateColabProxyURL(%q) accepted", badURL)
		}
	}

	goodTok := "sk-tlp-" + strings.Repeat("a", 64)
	if err := proxyclient.ValidateColabProxyToken(goodTok); err != nil {
		t.Fatalf("valid token rejected: %v", err)
	}
	for _, badTok := range []string{"", "sk-tlp-", "ya29.google", "1//refresh", "sk-tlpadm-123", "admin_secret", goodTok + " bad"} {
		if err := proxyclient.ValidateColabProxyToken(badTok); err == nil {
			t.Errorf("ValidateColabProxyToken(%q) accepted", badTok)
		}
	}
}

func TestColabChildEnvironment(t *testing.T) {
	const token = "sk-tlp-example"
	env := buildColabEnv([]string{"USER_SUPPLIED_ALIAS=" + token, "HOME=/original", "GOOGLE_APPLICATION_CREDENTIALS=/original/adc", "LANG=C"}, "https://example.test/colab", "/private/token", "/isolated", token)
	got := strings.Join(env, "\n")
	if strings.Contains(got, token) || strings.Contains(got, "/original") || !strings.Contains(got, "HOME=/isolated") || !strings.Contains(got, "LANG=C") {
		t.Fatal("unexpected Colab child environment")
	}
}

func TestResolveColabTokenFileAndEnv(t *testing.T) {
	dir := t.TempDir()
	goodTok := "sk-tlp-" + strings.Repeat("b", 64)
	tokFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokFile, []byte(goodTok+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := resolveColabToken(ColabOptions{TokenFile: tokFile})
	if err != nil || got != goodTok {
		t.Fatalf("token-file: got=%q err=%v", got, err)
	}
	// Reject world-readable token file.
	badFile := filepath.Join(dir, "open-token")
	if err := os.WriteFile(badFile, []byte(goodTok), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(badFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveColabToken(ColabOptions{TokenFile: badFile}); runtime.GOOS != "windows" && err == nil {
		t.Fatal("accepted non-private token file")
	}
	// Env file fallback works.
	t.Setenv(EnvColabProxyTokenFile, tokFile)
	if got, err := resolveColabToken(ColabOptions{}); err != nil || got != goodTok {
		t.Fatalf("env token file: got=%q err=%v", got, err)
	}
	// Reject passing both --token-file and --token.
	if _, err := resolveColabToken(ColabOptions{TokenFile: tokFile, Token: goodTok}); err == nil {
		t.Fatal("accepted both --token-file and --token")
	}
}

func TestParsePythonShebang(t *testing.T) {
	dir := t.TempDir()
	s1 := filepath.Join(dir, "direct")
	_ = os.WriteFile(s1, []byte("#!/opt/venv/bin/python\nimport sys\n"), 0700)
	if py, ok := parsePythonShebang(s1); !ok || py != "/opt/venv/bin/python" {
		t.Fatalf("direct shebang: %q %v", py, ok)
	}
	s2 := filepath.Join(dir, "shwrap")
	_ = os.WriteFile(s2, []byte("#!/bin/sh\n'''exec' '/opt/my venv/bin/python' \"$0\" \"$@\"\n' '''\n"), 0700)
	if py, ok := parsePythonShebang(s2); !ok || py != "/opt/my venv/bin/python" {
		t.Fatalf("sh wrapper shebang: %q %v", py, ok)
	}
}

func TestRunColabWithInstalledCLIAgainstMockProxy(t *testing.T) {
	colabBin, err := exec.LookPath("colab")
	if err != nil {
		t.Skip("google-colab-cli not installed on PATH")
	}
	const proxyToken = "sk-tlp-0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	var redirectMode atomic.Bool
	var deny atomic.Bool
	var seenAuth atomic.Value
	seenAuth.Store("")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		if deny.Load() {
			http.Error(w, "private-error-fixture", http.StatusForbidden)
			return
		}
		if redirectMode.Load() {
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
			return
		}
		switch r.URL.Path {
		case "/colab/tun/m/ccu-info":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, ")]}'\n{\"currentBalance\":123.45,\"consumptionRateHourly\":1.50,\"assignmentsCount\":2}")
		case "/colab/tun/m/assignments":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, ")]}'\n{\"assignments\":[]}")
		default:
			t.Errorf("unexpected proxied path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	tokFile := filepath.Join(dir, "proxy-token")
	if err := os.WriteFile(tokFile, []byte(proxyToken+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(dir, "state")

	// `usage` uses only the scoped client token.
	var out, errBuf bytes.Buffer
	err = RunColab(context.Background(), ColabOptions{
		URL:       srv.URL + "/colab",
		TokenFile: tokFile,
		Command:   colabBin,
		Args:      []string{"usage"},
		Out:       &out,
		Err:       &errBuf,
		StateDir:  stateDir,
	})
	if err != nil {
		t.Fatalf("RunColab usage failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errBuf.String())
	}
	if seenAuth.Load().(string) != "Bearer "+proxyToken {
		t.Fatalf("proxy did not receive scoped bearer token")
	}
	if !strings.Contains(out.String(), "123.45") || !strings.Contains(out.String(), "1.50") {
		t.Fatalf("unexpected usage output: %s", out.String())
	}
	if strings.Contains(out.String()+errBuf.String(), proxyToken) {
		t.Fatal("proxy token leaked to stdout/stderr")
	}

	// `sessions` succeeds with empty server assignments.
	out.Reset()
	errBuf.Reset()
	if err := RunColab(context.Background(), ColabOptions{
		URL:       srv.URL + "/colab",
		TokenFile: tokFile,
		Command:   colabBin,
		Args:      []string{"sessions"},
		Out:       &out,
		Err:       &errBuf,
		StateDir:  stateDir,
	}); err != nil {
		t.Fatalf("RunColab sessions failed: %v\nstdout: %s\nstderr: %s", err, out.String(), errBuf.String())
	}
	if !strings.Contains(out.String(), "No active sessions") {
		t.Fatalf("unexpected sessions output: %s", out.String())
	}

	// A revoked client should see the status, never the response body.
	deny.Store(true)
	errBuf.Reset()
	err = RunColab(t.Context(), ColabOptions{URL: srv.URL + "/colab", TokenFile: tokFile, Command: colabBin, Args: []string{"sessions"}, StateDir: stateDir, Out: &out, Err: &errBuf})
	if err == nil || !strings.Contains(errBuf.String(), "403") || strings.Contains(errBuf.String()+out.String(), "private-error-fixture") {
		t.Fatalf("expected safe HTTP 403 error, got %q", errBuf.String())
	}
	deny.Store(false)

	// Redirect from proxy is refused without following and never leaks token.
	redirectMode.Store(true)
	out.Reset()
	errBuf.Reset()
	err = RunColab(context.Background(), ColabOptions{
		URL:       srv.URL + "/colab",
		TokenFile: tokFile,
		Command:   colabBin,
		Args:      []string{"usage"},
		Out:       &out,
		Err:       &errBuf,
		StateDir:  stateDir,
	})
	if err == nil {
		t.Fatal("expected redirect failure")
	}
	if !strings.Contains(errBuf.String(), "redirects are disabled") {
		t.Fatalf("expected redirect error message, got stderr=%q", errBuf.String())
	}
	if strings.Contains(out.String()+errBuf.String(), proxyToken) {
		t.Fatal("proxy token leaked on redirect error")
	}
}

func TestColabAdapterControlPolicyAndHeaderScrub(t *testing.T) {
	pyBin, err := exec.LookPath("python3")
	if colabBin, e := exec.LookPath("colab"); e == nil {
		pyBin, err = resolveColabPython(colabBin)
	}
	if err != nil || exec.Command(pyBin, "-I", "-c", "import requests").Run() != nil {
		t.Skip("requires Python 3 and requests")
	}
	const proxyToken = "sk-tlp-abcdef0123456789abcdef0123456789abcdef0123456789abcdef0123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/colab/tun/m/assign" {
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{"ok":true}`)
			return
		}
		if r.URL.Path == "/colab/tun/m/unassign/m-s-123" {
			w.WriteHeader(200)
			_, _ = io.WriteString(w, `{}`)
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()

	adapterPath := filepath.Join(t.TempDir(), "colab_adapter.py")
	if err := os.WriteFile(adapterPath, colabAdapterScript, 0600); err != nil {
		t.Fatal(err)
	}
	testScript := `
import importlib.util, sys
spec = importlib.util.spec_from_file_location("colab_adapter", sys.argv[1])
mod = importlib.util.module_from_spec(spec)
spec.loader.exec_module(mod)

proxy_url = sys.argv[2]
token = sys.argv[3]
sess = mod.ControlSession(proxy_url, token)

# Allowed POST /tun/m/assign preserves existing query and merges params, and scrubs Authorization.
resp = sess.request("POST", "https://colab.research.google.com/tun/m/assign?nbh=abc", params={"authuser": "0"})
assert resp.status_code == 200, resp.status_code
assert resp.request.headers.get("Authorization") == "[redacted]", resp.request.headers

# Allowed POST /tun/m/unassign/<endpoint>.
resp2 = sess.request("POST", "https://colab.research.google.com/tun/m/unassign/m-s-123", params={"authuser": "0"})
assert resp2.status_code == 200, resp2.status_code
assert resp2.request.headers.get("Authorization") == "[redacted]"

# Blocked endpoints, hosts, traversal, and managed query params.
for method, url, params in [
    ("GET", "https://colab.research.google.com/tun/m/credentials-propagation/m-s-123", None),
    ("POST", "https://colab.research.google.com/tun/m/credentials-propagation/m-s-123", None),
    ("GET", "https://colab.pa.googleapis.com/v1/runtimes", None),
    ("GET", "https://oauth2.googleapis.com/tokeninfo", None),
    ("GET", "https://colab.research.google.com/tun/m/unassign/../credentials-propagation/x", None),
    ("GET", "https://colab.research.google.com/tun/m/unassign/a/b", None),
    ("GET", "https://colab.research.google.com/tun/m/ccu-info?access_token=bad", None),
    ("GET", "https://colab.research.google.com/tun/m/ccu-info", {"api_key": "bad"}),
]:
    try:
        sess.request(method, url, params=params)
        raise AssertionError(f"expected block for {method} {url}")
    except mod.AdapterError:
        pass
# Also verify captured imports in the official commands if installed.
from importlib.util import find_spec
if find_spec("colab_cli") is not None:
    mod.prepare_cli(sess)
    from colab_cli import auth, common
    from colab_cli.commands import automation
    assert common.state.client.session is sess
    for module in (auth, common, automation):
        assert module.get_credentials is mod.no_login, module.__name__
    assert auth._get_google_auth_credentials is auth._get_adc_credentials is mod.no_login
    import os
    assert os.environ["PYTHON_KEYRING_BACKEND"] == "keyring.backends.null.Keyring"
print("OK")
`
	cmd := exec.Command(pyBin, "-I", "-c", testScript, adapterPath, srv.URL+"/colab", proxyToken)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "OK") {
		t.Fatalf("python adapter policy test failed: %v\n%s", err, string(out))
	}
}
