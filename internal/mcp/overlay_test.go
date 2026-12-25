package mcp

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestParseConfigOverlay(t *testing.T) {
	t.Setenv("TEST_MCP_BIN", "/usr/local/bin/my-mcp")
	t.Setenv("TEST_MCP_HOST", "mcp.internal")
	t.Setenv("TEST_MCP_EMPTY", "")
	must.NoErr(t, os.Unsetenv("TEST_MCP_UNSET"))

	dir := t.TempDir()
	writeDoc := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		must.NoErr(t, os.WriteFile(p, []byte(body), 0o600))
		return p
	}

	claudeFile := writeDoc("claude.json", `{
		"$schema": "https://example.com/schema.json",
		"mcpServers": {
			"stdio-srv": {
				"command": "${TEST_MCP_BIN}",
				"args": ["--dir", "${TEST_MCP_UNSET:-/tmp/work}", "--empty=${TEST_MCP_EMPTY:-fallback}"],
				"env": {"API_KEY": "${TEST_MCP_UNSET}", "OPT": "${TEST_MCP_UNSET:-def}"},
				"unknownField": 123
			},
			"http-srv": {
				"type": "http",
				"url": "https://${TEST_MCP_HOST}:${TEST_MCP_UNSET:-8443}/mcp",
				"headers": {"Authorization": "${TEST_MCP_UNSET}"}
			}
		}
	}`)
	termLLMFile := writeDoc("term-llm.json", `{
		"servers": {
			"alpha": {
				"type": "stdio",
				"command": "alpha-mcp",
				"always_load": ["tool1"],
				"sampling": {"auto_approve": true}
			}
		}
	}`)
	overrideFile := writeDoc("override.json", `{
		"mcpServers": {
			"alpha": {
				"command": "alpha-v2",
				"args": ["--v2"]
			}
		}
	}`)
	badStdioFile := writeDoc("bad-stdio.json", `{"mcpServers":{"x":{"type":"stdio"}}}`)

	cases := []struct {
		name        string
		values      []string
		strict      bool
		wantNil     bool
		wantNames   []string
		wantErrSubs []string
		check       func(t *testing.T, o *ConfigOverlay)
	}{
		{
			name:    "empty non-strict returns nil",
			values:  nil,
			strict:  false,
			wantNil: true,
		},
		{
			name:      "empty strict returns empty strict overlay",
			values:    nil,
			strict:    true,
			wantNames: nil,
			check: func(t *testing.T, o *ConfigOverlay) {
				if !o.Strict {
					t.Fatal("expected Strict=true")
				}
			},
		},
		{
			name:      "claude file shape with env expansion and extra keys",
			values:    []string{claudeFile},
			wantNames: []string{"http-srv", "stdio-srv"},
			check: func(t *testing.T, o *ConfigOverlay) {
				s := o.Servers["stdio-srv"]
				if s.Command != "/usr/local/bin/my-mcp" {
					t.Fatalf("command = %q", s.Command)
				}
				wantArgs := []string{"--dir", "/tmp/work", "--empty=fallback"}
				if !reflect.DeepEqual(s.Args, wantArgs) {
					t.Fatalf("args = %#v, want %#v", s.Args, wantArgs)
				}
				// env and headers stay deferred (unexpanded at parse time).
				if s.Env["API_KEY"] != "${TEST_MCP_UNSET}" || s.Env["OPT"] != "${TEST_MCP_UNSET:-def}" {
					t.Fatalf("env = %#v", s.Env)
				}
				h := o.Servers["http-srv"]
				if h.URL != "https://mcp.internal:8443/mcp" {
					t.Fatalf("url = %q", h.URL)
				}
				if h.Headers["Authorization"] != "${TEST_MCP_UNSET}" {
					t.Fatalf("headers = %#v", h.Headers)
				}
				src, ok := o.ServerSource("stdio-srv")
				if !ok || src.Inline || src.Path != claudeFile {
					t.Fatalf("source = %+v, %v", src, ok)
				}
			},
		},
		{
			name:      "term-llm servers shape",
			values:    []string{termLLMFile},
			wantNames: []string{"alpha"},
			check: func(t *testing.T, o *ConfigOverlay) {
				s := o.Servers["alpha"]
				if s.Command != "alpha-mcp" || !reflect.DeepEqual(s.AlwaysLoad, []string{"tool1"}) {
					t.Fatalf("server = %+v", s)
				}
				if s.Sampling == nil || !s.Sampling.AutoApprove {
					t.Fatalf("sampling = %+v", s.Sampling)
				}
			},
		},
		{
			name:      "inline json with leading whitespace",
			values:    []string{"  {\"mcpServers\":{\"inline-one\":{\"command\":\"echo\"}}}  "},
			wantNames: []string{"inline-one"},
			check: func(t *testing.T, o *ConfigOverlay) {
				src, ok := o.ServerSource("inline-one")
				if !ok || !src.Inline || src.Path != "" {
					t.Fatalf("source = %+v, %v", src, ok)
				}
			},
		},
		{
			name:      "later document overrides earlier on duplicate name",
			values:    []string{termLLMFile, overrideFile},
			wantNames: []string{"alpha"},
			check: func(t *testing.T, o *ConfigOverlay) {
				s := o.Servers["alpha"]
				if s.Command != "alpha-v2" || !reflect.DeepEqual(s.Args, []string{"--v2"}) {
					t.Fatalf("override server = %+v", s)
				}
				src, ok := o.ServerSource("alpha")
				if !ok || src.Path != overrideFile {
					t.Fatalf("override source = %+v, %v", src, ok)
				}
			},
		},
		{
			name:        "both mcpServers and servers rejected",
			values:      []string{`{"mcpServers":{},"servers":{}}`},
			wantErrSubs: []string{"--mcp-config #1 (inline)", "both"},
		},
		{
			name:        "neither mcpServers nor servers rejected",
			values:      []string{`{"other":{}}`},
			wantErrSubs: []string{"--mcp-config #1 (inline)", "mcpServers", "servers"},
		},
		{
			name:        "null servers map rejected",
			values:      []string{`{"mcpServers":null}`},
			wantErrSubs: []string{"--mcp-config #1 (inline)", "must be a JSON object"},
		},
		{
			name:        "linked_devices rejected",
			values:      []string{`{"servers":{"a":{"command":"echo","linked_devices":true}}}`},
			wantErrSubs: []string{"server \"a\"", "linked_devices"},
		},
		{
			name:        "linked_installer rejected",
			values:      []string{`{"servers":{"a":{"command":"echo","linked_installer":"dev-1"}}}`},
			wantErrSubs: []string{"server \"a\"", "linked_installer"},
		},
		{
			name:        "sse transport rejected",
			values:      []string{`{"mcpServers":{"a":{"type":"sse","url":"https://example.com/sse"}}}`},
			wantErrSubs: []string{"server \"a\"", "sse"},
		},
		{
			name:        "unknown transport type rejected",
			values:      []string{`{"mcpServers":{"a":{"type":"websocket","url":"wss://example.com"}}}`},
			wantErrSubs: []string{"server \"a\"", "websocket"},
		},
		{
			name:        "invalid server name rejected",
			values:      []string{`{"mcpServers":{"bad__name":{"command":"echo"}}}`},
			wantErrSubs: []string{"server \"bad__name\"", "invalid MCP server name"},
		},
		{
			name:        "reserved server name rejected",
			values:      []string{`{"mcpServers":{"webmcp":{"command":"echo"}}}`},
			wantErrSubs: []string{"server \"webmcp\"", "reserved"},
		},
		{
			name:        "stdio without command cites index and path",
			values:      []string{termLLMFile, badStdioFile},
			wantErrSubs: []string{"--mcp-config #2 (" + badStdioFile + ")", "server \"x\"", "stdio transport requires command"},
		},
		{
			name:        "http without url rejected",
			values:      []string{`{"mcpServers":{"h":{"type":"http"}}}`},
			wantErrSubs: []string{"server \"h\"", "http transport requires url"},
		},
		{
			name:        "both url and command rejected",
			values:      []string{`{"mcpServers":{"both":{"command":"echo","url":"https://example.com"}}}`},
			wantErrSubs: []string{"server \"both\"", "cannot specify both url and command"},
		},
		{
			name:        "stdio with url rejected",
			values:      []string{`{"mcpServers":{"s":{"type":"stdio","url":"https://example.com"}}}`},
			wantErrSubs: []string{"server \"s\"", "stdio transport cannot specify url"},
		},
		{
			name:        "unset env var in command rejected",
			values:      []string{`{"mcpServers":{"s":{"command":"${TEST_MCP_UNSET}"}}}`},
			wantErrSubs: []string{"server \"s\"", "command", "TEST_MCP_UNSET"},
		},
		{
			name:        "unset env var in args rejected",
			values:      []string{`{"mcpServers":{"s":{"command":"echo","args":["ok","${TEST_MCP_UNSET}"]}}}`},
			wantErrSubs: []string{"server \"s\"", "args[1]", "TEST_MCP_UNSET"},
		},
		{
			name:        "unset env var in url rejected",
			values:      []string{`{"mcpServers":{"s":{"type":"http","url":"https://${TEST_MCP_UNSET}/mcp"}}}`},
			wantErrSubs: []string{"server \"s\"", "url", "TEST_MCP_UNSET"},
		},
		{
			name:        "missing file rejected with source label",
			values:      []string{filepath.Join(dir, "does-not-exist.json")},
			wantErrSubs: []string{"--mcp-config #1", "does-not-exist.json"},
		},
		{
			name:        "empty value rejected",
			values:      []string{"   "},
			wantErrSubs: []string{"--mcp-config #1", "empty"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseConfigOverlay(tc.values, tc.strict)
			if len(tc.wantErrSubs) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %v, got nil (overlay=%+v)", tc.wantErrSubs, got)
				}
				for _, sub := range tc.wantErrSubs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error = %q, missing %q", err.Error(), sub)
					}
				}
				return
			}
			must.NoErr(t, err)
			if tc.wantNil {
				if got != nil {
					t.Fatalf("expected nil overlay, got %+v", got)
				}
				return
			}
			if got == nil {
				t.Fatal("expected non-nil overlay")
			}
			if !reflect.DeepEqual(got.Names(), tc.wantNames) {
				t.Fatalf("Names() = %v, want %v", got.Names(), tc.wantNames)
			}
			if tc.check != nil {
				tc.check(t, got)
			}
		})
	}
}

func TestParseConfigOverlayEmbeddedEnvAndHeaders(t *testing.T) {
	t.Setenv("TEST_MCP_TOKEN", "secret")
	must.NoErr(t, os.Unsetenv("TEST_MCP_UNSET"))
	cases := []struct {
		name        string
		doc         string
		wantEnv     map[string]string
		wantHeaders map[string]string
		wantErrSubs []string
	}{
		{
			name: "embedded references expand at parse time; whole references stay deferred",
			doc: `{"mcpServers":{"s":{"type":"http","url":"https://example.test/mcp",
				"headers":{"Authorization":"Bearer ${TEST_MCP_TOKEN}","X-Whole":"${TEST_MCP_UNSET}","X-Op":"op://vault/item/field"}}}}`,
			wantHeaders: map[string]string{"Authorization": "Bearer secret", "X-Whole": "${TEST_MCP_UNSET}", "X-Op": "op://vault/item/field"},
		},
		{
			name:    "embedded default expands",
			doc:     `{"mcpServers":{"s":{"command":"x","env":{"P":"${TEST_MCP_UNSET:-x}/p","Q":"$(echo hi)"}}}}`,
			wantEnv: map[string]string{"P": "x/p", "Q": "$(echo hi)"},
		},
		{
			name:        "unset embedded variable names server and field",
			doc:         `{"mcpServers":{"s":{"type":"http","url":"https://example.test/mcp","headers":{"Authorization":"Bearer ${TEST_MCP_UNSET}"}}}}`,
			wantErrSubs: []string{`server "s"`, `headers["Authorization"]`, "TEST_MCP_UNSET"},
		},
		{
			name:        "unset embedded env variable rejected",
			doc:         `{"mcpServers":{"s":{"command":"x","env":{"P":"a-${TEST_MCP_UNSET}"}}}}`,
			wantErrSubs: []string{`server "s"`, `env["P"]`, "TEST_MCP_UNSET"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ParseConfigOverlay([]string{tc.doc}, false)
			if len(tc.wantErrSubs) > 0 {
				if err == nil {
					t.Fatalf("expected error containing %v", tc.wantErrSubs)
				}
				for _, sub := range tc.wantErrSubs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error = %q, missing %q", err.Error(), sub)
					}
				}
				return
			}
			must.NoErr(t, err)
			server := got.Servers["s"]
			if tc.wantEnv != nil && !reflect.DeepEqual(server.Env, tc.wantEnv) {
				t.Errorf("Env = %v, want %v", server.Env, tc.wantEnv)
			}
			if tc.wantHeaders != nil && !reflect.DeepEqual(server.Headers, tc.wantHeaders) {
				t.Errorf("Headers = %v, want %v", server.Headers, tc.wantHeaders)
			}
		})
	}
}

func TestConfigOverlayNilSafe(t *testing.T) {
	var o *ConfigOverlay
	if names := o.Names(); names != nil {
		t.Fatalf("nil Names() = %v, want nil", names)
	}
	if src, ok := o.ServerSource("x"); ok || src != (OverlaySource{}) {
		t.Fatalf("nil ServerSource = %+v, %v", src, ok)
	}
}

func TestManagerOverlayMergeCollisionStrictAndReload(t *testing.T) {
	t.Run("non-strict merges with mcp.json and keeps overlay across reloads", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"servers":{"global":{"command":"g-mcp"}}}`), 0o600))

		overlay, err := ParseConfigOverlay([]string{`{"mcpServers":{"overlay":{"command":"o-mcp"}}}`}, false)
		must.NoErr(t, err)
		mgr := NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig(), "first LoadConfig")
		if got := mgr.Config().ServerNames(); !reflect.DeepEqual(got, []string{"global", "overlay"}) {
			t.Fatalf("first ServerNames = %v", got)
		}
		if got := mgr.OverlayNames(); !reflect.DeepEqual(got, []string{"overlay"}) {
			t.Fatalf("OverlayNames = %v", got)
		}
		if mgr.StrictConfig() {
			t.Fatal("expected StrictConfig=false")
		}
		// Reloading a second time must keep the overlay.
		must.NoErr(t, mgr.LoadConfig(), "second LoadConfig")
		if got := mgr.Config().ServerNames(); !reflect.DeepEqual(got, []string{"global", "overlay"}) {
			t.Fatalf("second ServerNames = %v", got)
		}
	})

	t.Run("non-strict collision with mcp.json errors", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"servers":{"shared":{"command":"g-mcp"}}}`), 0o600))

		overlay, err := ParseConfigOverlay([]string{`{"mcpServers":{"shared":{"command":"o-mcp"}}}`}, false)
		must.NoErr(t, err)
		mgr := NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		err = mgr.LoadConfig()
		if err == nil {
			t.Fatal("expected collision error")
		}
		if !strings.Contains(err.Error(), `conflicts with configured server`) || !strings.Contains(err.Error(), "--strict-mcp-config") {
			t.Fatalf("unexpected collision error: %v", err)
		}
	})

	t.Run("strict skips malformed mcp.json", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{broken json`), 0o600))

		overlay, err := ParseConfigOverlay([]string{`{"mcpServers":{"only":{"command":"only-mcp"}}}`}, true)
		must.NoErr(t, err)
		mgr := NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig(), "strict LoadConfig should skip malformed mcp.json")
		if !mgr.StrictConfig() {
			t.Fatal("expected StrictConfig=true")
		}
		if got := mgr.Config().ServerNames(); !reflect.DeepEqual(got, []string{"only"}) {
			t.Fatalf("ServerNames = %v", got)
		}
	})

	t.Run("SetConfigOverlay preserves policy identity", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		policyCfg := "mcp:\n  servers:\n    secret:\n      agents: [trusted-agent]\n"
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(policyCfg), 0o600))

		overlay, err := ParseConfigOverlay([]string{`{"mcpServers":{"secret":{"command":"secret-mcp"}}}`}, true)
		must.NoErr(t, err)

		allowedMgr := NewUnloadedManager(WithPolicyIdentity("trusted-agent"))
		allowedMgr.SetConfigOverlay(overlay)
		must.NoErr(t, allowedMgr.LoadConfig())
		must.NoErr(t, allowedMgr.ValidateSelection([]string{"secret"}), "trusted agent should be allowed after SetConfigOverlay")

		deniedMgr := NewUnloadedManager(WithPolicyIdentity("other-agent"))
		deniedMgr.SetConfigOverlay(overlay)
		must.NoErr(t, deniedMgr.LoadConfig())
		if err := deniedMgr.ValidateSelection([]string{"secret"}); err == nil {
			t.Fatal("untrusted agent should be denied after SetConfigOverlay")
		}
	})
}
