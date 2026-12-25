package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

const demoOrigin = "https://bridge.example.com"

type demoBridge struct {
	service                  atomic.Pointer[Service]
	t                        *testing.T
	opts                     Options
	bridge, issuer, resource *httptest.Server
	library                  *demoLibrary
	admin, csrf              string
	browser                  *http.Client
}

func newDemoBridge(t *testing.T, asJSON bool) *demoBridge {
	return newDemoWithAdmin(t, asJSON, "gateway")
}

func newDemoWithAdmin(t *testing.T, asJSON bool, mode string) *demoBridge {
	dir := t.TempDir()
	d := &demoBridge{t: t, admin: randomToken(""), library: &demoLibrary{t: t, streamDone: make(chan struct{})}}
	d.opts = Options{Auth: "bearer", StateDir: filepath.Join(dir, "state"), AdminTokenFile: filepath.Join(dir, "admin"), RequestTimeout: 10 * time.Second}
	must.NoErr(t, os.WriteFile(d.opts.AdminTokenFile, []byte(d.admin), 0600))
	if mode == "passkey" {
		d.opts.Auth = "passkey"
		d.opts.PasskeyBootstrapTokenFile = filepath.Join(dir, "bootstrap")
		must.NoErr(t, os.WriteFile(d.opts.PasskeyBootstrapTokenFile, []byte(hostSecret), 0600))
	}
	if mode == "stateless" {
		d.library.sdk = demoResourcesServer()
	} else {
		d.library.sdk = demoSDKServer(t, asJSON, &d.library.reads)
	}
	d.resource = httptest.NewTLSServer(d.library)
	t.Cleanup(d.resource.Close)
	d.bridge = httptest.NewUnstartedServer(nil)
	d.opts.PublicURL = demoOrigin
	d.issuer = httptest.NewTLSServer(&demoAuthority{t: t, origin: d.opts.PublicURL, postAuth: mode == "stateless"})
	t.Cleanup(d.issuer.Close)
	d.open()
	t.Cleanup(func() { d.service.Load().Close() })
	d.bridge.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { d.service.Load().ServeHTTP(w, r) })
	d.bridge.StartTLS()
	t.Cleanup(d.bridge.Close)
	d.browser = d.client()
	d.browser.Jar, _ = cookiejar.New(nil)
	return d
}

func (d *demoBridge) open() {
	s, err := Open(d.opts)
	must.NoErr(d.t, err)
	s.mcp.Client.Transport = demoLocalTransport(d.issuer, d.resource)
	d.service.Store(s)
}

func (d *demoBridge) client() *http.Client {
	transport := demoTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme+"://"+r.URL.Host != demoOrigin {
			return nil, errors.New("unexpected Bridge destination")
		}
		req := r.Clone(r.Context())
		req.URL.Host = d.bridge.Listener.Addr().String()
		req.Host = r.URL.Host
		return d.bridge.Client().Transport.RoundTrip(req)
	})
	return &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

type demoServer struct {
	ID, Status, Callback, Issuer string
	ClientURL                    string `json:"client_url"`
	Version                      int64
	Approved                     []string
}

func (d *demoBridge) api(path string, in, out any) {
	d.t.Helper()
	method := "GET"
	var body bytes.Buffer
	if in != nil {
		method = "POST"
		must.NoErr(d.t, json.NewEncoder(&body).Encode(in))
	}
	req, err := http.NewRequestWithContext(d.t.Context(), method, demoOrigin+"/_proxy/api/"+path, &body)
	must.NoErr(d.t, err)
	req.Header.Set("Authorization", "Bearer "+d.admin)
	req.Header.Set("Origin", demoOrigin)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-CSRF-Token", d.csrf)
	resp, err := d.browser.Do(req)
	if err != nil {
		d.t.Fatalf("admin %s failed", path)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode/100 != 2 {
		d.t.Fatalf("admin %s: status %d", path, resp.StatusCode)
	}
	for _, secret := range []string{demoSecret, "access-first", "refresh-first", "access-next", "refresh-next"} {
		if bytes.Contains(data, []byte(secret)) {
			d.t.Fatalf("secret in %s", path)
		}
	}
	if out != nil && json.Unmarshal(data, out) != nil {
		d.t.Fatalf("invalid %s reply", path)
	}
}

func (d *demoBridge) state() demoServer {
	d.t.Helper()
	var state struct {
		CSRF        string
		MCP         []demoServer
		Unavailable string `json:"mcp_unavailable"`
	}
	d.api("state", nil, &state)
	d.csrf = state.CSRF
	if state.Unavailable != "" || d.csrf == "" {
		d.t.Fatal("MCP unavailable or missing CSRF")
	}
	if len(state.MCP) == 0 {
		return demoServer{}
	}
	if len(state.MCP) != 1 || state.MCP[0].ID != "library" {
		d.t.Fatal("unexpected MCP state")
	}
	return state.MCP[0]
}

func (d *demoBridge) action(action string, fields map[string]any, result any) {
	d.t.Helper()
	s := d.state()
	if fields == nil {
		fields = map[string]any{}
	}
	fields["id"] = "library"
	if action != "draft" {
		fields["version"] = s.Version
	}
	d.api("mcp/"+action, fields, result)
}

func (d *demoBridge) signIn() {
	var draft demoServer
	d.action("draft", map[string]any{"label": "Demo library", "url": demoResource}, &draft)
	if draft.Issuer != demoIssuer || draft.Status != "draft" || !strings.HasPrefix(draft.Callback, demoOrigin+"/_proxy/mcp/") {
		d.t.Fatal("invalid draft")
	}
	d.action("register", map[string]any{"client_id": demoClientID, "client_secret": demoSecret}, nil)
	var start struct {
		URL string `json:"authorization_url"`
	}
	d.action("start", nil, &start)
	if !strings.HasPrefix(start.URL, demoIssuer+"/authorize?") {
		d.t.Fatal("unexpected authorization endpoint")
	}
	issuer := &http.Client{Transport: demoLocalTransport(d.issuer, d.resource), CheckRedirect: d.browser.CheckRedirect, Timeout: 10 * time.Second}
	auth, err := issuer.Get(start.URL)
	must.NoErr(d.t, err, "authorize failed")
	auth.Body.Close()
	callback := auth.Header.Get("Location")
	if auth.StatusCode != 303 || !strings.HasPrefix(callback, draft.Callback+"?") {
		d.t.Fatal("wrong redirect URI")
	}
	res, err := d.browser.Get(callback)
	must.NoErr(d.t, err, "callback failed")
	res.Body.Close()
	if res.StatusCode != 303 || res.Header.Get("Location") != "/_proxy/mcp/complete?result=review" {
		d.t.Fatalf("expected clean callback redirect, got %d", res.StatusCode)
	}
	var pending struct {
		Status, Scope string
		Version       int64
	}
	d.api("mcp/pending", nil, &pending)
	if pending.Status != "review" || pending.Scope != "sample.read" || pending.Version != d.state().Version {
		d.t.Fatalf("expected candidate review, got %s", pending.Status)
	}
	other := demoBridge{t: d.t, browser: d.client(), admin: d.admin}
	other.api("mcp/pending", nil, &pending)
	if pending.Status != "none" {
		d.t.Fatal("another browser saw candidate")
	}
	d.action("confirm", map[string]any{"account": "Disposable account"}, nil)
	if d.state().Status != "connected" {
		d.t.Fatal("sign-in did not activate")
	}
}

func (d *demoBridge) approve(name string) string {
	var grant struct{ Token string }
	d.action("approve", map[string]any{"name": name}, &grant)
	if grant.Token == "" {
		d.t.Fatal("missing downstream token")
	}
	return grant.Token
}

func TestMCPDemoBridge(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(map[bool]string{false: "SSE", true: "JSON"}[asJSON], func(t *testing.T) {
			d := newDemoBridge(t, asJSON)
			d.signIn()
			var probe struct {
				Protocol string
				Tools    []string
				Partial  bool
			}
			d.action("test", nil, &probe)
			if probe.Partial || len(probe.Tools) != 1 || probe.Tools[0] != "read_sample" || probe.Protocol == "" || d.library.reads.Load() != 0 {
				t.Fatal("capability check failed or called a tool")
			}
			token := d.approve("Reader")
			s := d.state()
			if len(s.Approved) != 1 || s.ClientURL != demoOrigin+"/mcp/library/" {
				t.Fatal("missing client mount or approval")
			}
			sdk := d.client()
			local := sdk.Transport
			sdk.Transport = demoTransport(func(r *http.Request) (*http.Response, error) {
				req := r.Clone(r.Context())
				req.Header.Set("Authorization", "Bearer "+token)
				return local.RoundTrip(req)
			})
			demoSDKRead(t, sdk, s.ClientURL)
			c := demoHTTP{t: t, client: d.client(), endpoint: strings.TrimSuffix(s.ClientURL, "/")}
			c.send("GET", "", 401)
			c.bearer = token
			c.send("GET", "", 405)
			c.origin = "https://untrusted.example.org"
			c.send("POST", demoInit, 403)
			c.origin = demoOrigin
			d.library.rejectFirst.Store(true)
			c.send("POST", demoInit, 503)
			c.read()
			raw := c
			raw.session = d.library.upstreamSession.Load().(string)
			if raw.session == c.session {
				t.Fatal("upstream session handle leaked")
			}
			raw.send("DELETE", "", 404)
			// Preserve custody and approvals but not volatile handles across restart.
			must.NoErr(t, d.service.Load().Close())
			d.open()
			c.send("POST", `{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{}}`, 404)
			c.session = ""
			c.read()
			second := c
			second.bearer = d.approve("Another reader")
			second.send("DELETE", "", 404)
			c.send("DELETE", "", 204)
			c.send("DELETE", "", 404)
			c.session = ""
			d.pauseDuringStream(&c)
			c.send("POST", demoInit, 503)
			d.action("pause", map[string]any{"paused": false}, nil)
			d.action("remove", map[string]any{"caller": s.Approved[0]}, nil)
			c.send("POST", demoInit, 403)
			if d.library.reads.Load() != 3 {
				t.Fatal("expected one read per initialized client")
			}
			d.action("disconnect", nil, nil)
			d.action("delete", nil, nil)
			if d.state().ID != "" {
				t.Fatal("registration still present")
			}
		})
	}
}

// A committed SSE response cannot be replaced with a JSON error. Pausing
// must close both the downstream stream and the outstanding upstream request.
func (d *demoBridge) pauseDuringStream(c *demoHTTP) {
	d.t.Helper()
	d.library.holdNext.Store(true)
	resp := c.request("POST", demoInit)
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream" {
		d.t.Fatalf("expected SSE stream, got status %d", resp.StatusCode)
	}
	first := make([]byte, len(demoEvent))
	if _, err := io.ReadFull(resp.Body, first); err != nil || string(first) != demoEvent {
		d.t.Fatal("missing initial event")
	}
	d.action("pause", map[string]any{"paused": true}, nil)
	select {
	case <-d.library.streamDone:
	case <-time.After(3 * time.Second):
		d.t.Fatal("upstream not canceled on pause")
	}
	if data, err := io.ReadAll(resp.Body); len(data) != 0 || errors.Is(err, context.DeadlineExceeded) {
		d.t.Fatal("stream did not end cleanly on pause")
	}
}

func TestMCPDemoChromium(t *testing.T) {
	if os.Getenv("MCP_DEMO_CHROMIUM") != "1" {
		t.Skip("set MCP_DEMO_CHROMIUM=1 after building frontend")
	}
	for _, mode := range []string{"gateway", "cookie", "passkey"} {
		t.Run(mode, func(t *testing.T) { runDemoChromium(t, mode) })
	}
}

func runDemoChromium(t *testing.T, mode string) {
	d := newDemoWithAdmin(t, false, mode)
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "node", filepath.Join("testdata", "mcp-demo.cjs"))
	// Both httptest servers use the same test certificate. Trust only its key,
	// and keep the browser process isolated from ambient credentials and proxies.
	key := sha256.Sum256(d.bridge.Certificate().RawSubjectPublicKeyInfo)
	cmd.Env = []string{"DEMO_MODE=" + mode, "DEMO_BOOTSTRAP=" + hostSecret, "DEMO_BRIDGE=" + d.bridge.Listener.Addr().String(), "DEMO_ISSUER=" + d.issuer.Listener.Addr().String(), "DEMO_ADMIN=" + d.admin, "DEMO_SPKI=" + base64.StdEncoding.EncodeToString(key[:])}
	for _, name := range []string{"PATH", "HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "CHROME_PATH", "MCP_DEMO_SCREENSHOTS"} {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Chromium: %v, %s", err, out)
	}
	t.Logf("Chromium layout and navigation:\n%s", out)
	if s := d.state(); s.Status != "connected" || len(s.Approved) != 1 || d.library.reads.Load() != 0 {
		t.Fatal("expected connection without tool execution")
	}
	d.action("disconnect", nil, nil)
	d.action("delete", nil, nil)
}
