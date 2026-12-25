package mcpstart

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/mcptest"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newTestOverlayHTTPServers(t *testing.T) (readyURL, emptyURL, authURL string) {
	t.Helper()
	readySrv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "ready", Version: "1"}, nil)
	sdkmcp.AddTool(readySrv, &sdkmcp.Tool{Name: "ping", Description: "ping"}, func(context.Context, *sdkmcp.CallToolRequest, struct{}) (*sdkmcp.CallToolResult, any, error) {
		return &sdkmcp.CallToolResult{Content: []sdkmcp.Content{&sdkmcp.TextContent{Text: "pong"}}}, nil, nil
	})
	emptySrv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "empty", Version: "1"}, nil)

	readyHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return readySrv }, &sdkmcp.StreamableHTTPOptions{Stateless: true})
	emptyHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return emptySrv }, &sdkmcp.StreamableHTTPOptions{Stateless: true})

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ready":
			readyHandler.ServeHTTP(w, r)
		case "/empty":
			emptyHandler.ServeHTTP(w, r)
		case "/auth":
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
			w.WriteHeader(http.StatusUnauthorized)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts.URL + "/ready", ts.URL + "/empty", ts.URL + "/auth"
}

func writeOverlayJSON(t *testing.T, servers map[string]mcp.ServerConfig) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "overlay.json")
	data, err := json.Marshal(map[string]any{"mcpServers": servers})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(path, data, 0o600))
	return path
}

func TestOverlaySelectionAndPersistence(t *testing.T) {
	readyURL, _, _ := newTestOverlayHTTPServers(t)
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{
		"global_a": {URL: readyURL},
		"global_b": {URL: readyURL},
	})
	mcpJSONPath := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm", "mcp.json")
	beforeBytes, err := os.ReadFile(mcpJSONPath)
	must.NoErr(t, err)

	overlayPath := writeOverlayJSON(t, map[string]mcp.ServerConfig{
		"ov_a": {URL: readyURL},
		"ov_b": {URL: readyURL},
	})
	overlay, err := mcp.ParseConfigOverlay([]string{overlayPath}, false)
	must.NoErr(t, err)

	t.Run("implicit unions overlay with default and excludes overlay from Durable", func(t *testing.T) {
		var warnings bytes.Buffer
		prepared, err := PrepareSelection("", "global_a,missing_global", false, &warnings, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay})
		must.NoErr(t, err, "PrepareSelection")
		if prepared.Active != "global_a,ov_a,ov_b" {
			t.Fatalf("Active = %q, want global_a,ov_a,ov_b", prepared.Active)
		}
		if prepared.Durable != "global_a" {
			t.Fatalf("Durable = %q, want global_a", prepared.Durable)
		}
		if !prepared.CanPersist() {
			t.Fatal("expected CanPersist=true for non-strict loaded selection")
		}
		if !strings.Contains(warnings.String(), "missing_global") {
			t.Fatalf("expected implicit repair warning for missing_global, got %q", warnings.String())
		}
	})

	t.Run("explicit --mcp subset does not auto-select remaining overlay servers", func(t *testing.T) {
		var warnings bytes.Buffer
		prepared, err := PrepareSelection("", "ov_a", true, &warnings, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay})
		must.NoErr(t, err, "PrepareSelection")
		if prepared.Active != "ov_a" {
			t.Fatalf("Active = %q, want ov_a", prepared.Active)
		}
		if prepared.Durable != "" {
			t.Fatalf("Durable = %q, want empty (overlay excluded)", prepared.Durable)
		}
		if !prepared.CanPersist() {
			t.Fatal("expected CanPersist=true for non-strict explicit")
		}
		// Remaining overlay servers stay in catalogue.
		if got := prepared.Manager.AvailableServers(); !reflect.DeepEqual(got, []string{"global_a", "global_b", "ov_a", "ov_b"}) {
			t.Fatalf("AvailableServers = %v", got)
		}
	})

	t.Run("SkipAutoSelect keeps overlay in catalogue without starting it", func(t *testing.T) {
		var warnings bytes.Buffer
		prepared, err := PrepareSelection("", "global_a", false, &warnings, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay, SkipAutoSelect: true})
		must.NoErr(t, err, "PrepareSelection")
		if prepared.Active != "global_a" || prepared.Durable != "global_a" {
			t.Fatalf("Active=%q Durable=%q, want global_a", prepared.Active, prepared.Durable)
		}
		if got := prepared.Manager.AvailableServers(); !reflect.DeepEqual(got, []string{"global_a", "global_b", "ov_a", "ov_b"}) {
			t.Fatalf("AvailableServers = %v", got)
		}
	})

	t.Run("strict CanPersist is false across implicit, explicit, and empty selections", func(t *testing.T) {
		strictOverlay, err := mcp.ParseConfigOverlay([]string{overlayPath}, true)
		must.NoErr(t, err)
		for _, tc := range []struct {
			name        string
			selection   string
			explicit    bool
			wantAct     string
			wantDurable string
		}{
			{name: "implicit with saved global", selection: "global_a", explicit: false, wantAct: "ov_a,ov_b", wantDurable: "global_a"},
			{name: "explicit overlay", selection: "ov_a", explicit: true, wantAct: "ov_a"},
			{name: "explicit empty", selection: "", explicit: true, wantAct: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var warnings bytes.Buffer
				prepared, err := PrepareSelection("", tc.selection, tc.explicit, &warnings, OverlayLoader(strictOverlay, nil), PrepareOptions{Overlay: strictOverlay})
				must.NoErr(t, err, "PrepareSelection")
				if prepared.Active != tc.wantAct {
					t.Fatalf("Active = %q, want %q", prepared.Active, tc.wantAct)
				}
				if prepared.CanPersist() {
					t.Fatal("strict overlay must never allow persistence")
				}
				if prepared.Durable != tc.wantDurable {
					t.Fatalf("strict Durable = %q, want %q", prepared.Durable, tc.wantDurable)
				}
			})
		}
	})

	t.Run("strict keeps the requested global selection as Durable through Enable", func(t *testing.T) {
		strictOverlay, err := mcp.ParseConfigOverlay([]string{overlayPath}, true)
		must.NoErr(t, err)
		var warnings bytes.Buffer
		prepared, err := PrepareSelection("", "global_b,global_a", false, &warnings, OverlayLoader(strictOverlay, nil), PrepareOptions{Overlay: strictOverlay})
		must.NoErr(t, err, "PrepareSelection")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		mgr, err := prepared.Enable(ctx, engine.NewEngine(nil, engine.NewToolRegistry()), &warnings, &MCPOptions{ImplicitSelection: true})
		if err != nil {
			t.Fatalf("Enable: %v\n%s", err, warnings.String())
		}
		defer mgr.StopAll()
		if prepared.Active != "ov_a,ov_b" {
			t.Fatalf("Active = %q, want ov_a,ov_b", prepared.Active)
		}
		if prepared.Durable != "global_a,global_b" {
			t.Fatalf("Durable = %q, want global_a,global_b (requested, unrepaired)", prepared.Durable)
		}
	})

	t.Run("CarryOverlay auto-selects only carried overlay servers on a fresh switch", func(t *testing.T) {
		var warnings bytes.Buffer
		prepared, err := PrepareSelection("", "global_a", false, &warnings, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay, SkipAutoSelect: true, CarryOverlay: []string{"ov_b", "not_overlay"}})
		must.NoErr(t, err, "PrepareSelection")
		if prepared.Active != "global_a,ov_b" {
			t.Fatalf("Active = %q, want global_a,ov_b", prepared.Active)
		}
		if prepared.Durable != "global_a" {
			t.Fatalf("Durable = %q, want global_a", prepared.Durable)
		}
	})

	afterBytes, err := os.ReadFile(mcpJSONPath)
	must.NoErr(t, err)
	if !bytes.Equal(beforeBytes, afterBytes) {
		t.Fatalf("global mcp.json was modified!\nbefore: %s\nafter:  %s", beforeBytes, afterBytes)
	}
}

func TestOverlayLoadErrorFatalEvenForImplicit(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	cfgDir := filepath.Join(xdg, "term-llm")
	must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte("{malformed"), 0o600))
	overlay, err := mcp.ParseConfigOverlay([]string{`{"mcpServers":{"ov":{"command":"echo"}}}`}, false)
	must.NoErr(t, err)
	var warnings bytes.Buffer
	if _, err := PrepareSelection("", "", false, &warnings, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay}); err == nil {
		t.Fatal("expected fatal load error when overlay is present and mcp.json is malformed")
	}
}

func TestOverlayBestEffortVsRequiredFailures(t *testing.T) {
	readyURL, emptyURL, authURL := newTestOverlayHTTPServers(t)
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{
		"global_ready": {URL: readyURL},
	})
	cfgDir := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "term-llm")
	policyYAML := "mcp:\n  servers:\n    ov_denied:\n      agents: [other-agent]\n"
	must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "config.yaml"), []byte(policyYAML), 0o600))

	overlayPath := writeOverlayJSON(t, map[string]mcp.ServerConfig{
		"ov_ready":  {URL: readyURL},
		"ov_denied": {URL: readyURL},
		"ov_failed": {Command: filepath.Join(t.TempDir(), "does-not-exist-bin")},
		"ov_auth":   {URL: authURL},
		"ov_empty":  {URL: emptyURL},
	})
	overlay, err := mcp.ParseConfigOverlay([]string{overlayPath}, false)
	must.NoErr(t, err)

	t.Run("auto-selected overlay failures are skipped with loud warnings while healthy server runs", func(t *testing.T) {
		var feedback bytes.Buffer
		prepared, err := PrepareSelection("allowed-agent", "", false, &feedback, OverlayLoader(overlay, nil), PrepareOptions{Overlay: overlay})
		must.NoErr(t, err, "PrepareSelection")
		if !strings.Contains(feedback.String(), `warning: MCP server "ov_denied" from --mcp-config skipped:`) {
			t.Fatalf("missing policy-denied warning: %s", feedback.String())
		}

		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		mgr, err := prepared.Enable(ctx, engine.NewEngine(nil, engine.NewToolRegistry()), &feedback, &MCPOptions{
			ImplicitSelection: true,
			PolicyIdentity:    "allowed-agent",
		})
		if err != nil {
			t.Fatalf("Enable failed when healthy overlay server existed: %v\nfeedback:\n%s", err, feedback.String())
		}
		defer mgr.StopAll()

		if prepared.Active != "ov_ready" {
			t.Fatalf("Active = %q, want ov_ready", prepared.Active)
		}
		if prepared.Durable != "" {
			t.Fatalf("Durable = %q, want empty", prepared.Durable)
		}
		if got := mgr.EnabledServers(); !reflect.DeepEqual(got, []string{"ov_ready"}) {
			t.Fatalf("EnabledServers = %v, want [ov_ready]", got)
		}
		out := feedback.String()
		for _, skipped := range []string{"ov_failed", "ov_auth", "ov_empty"} {
			want := `warning: MCP server "` + skipped + `" from --mcp-config skipped:`
			if !strings.Contains(out, want) {
				t.Errorf("feedback missing %q:\n%s", want, out)
			}
		}
		if !strings.Contains(out, "term-llm mcp login --mcp-config "+overlayPath+" ov_auth") {
			t.Errorf("auth skip warning missing --mcp-config login hint:\n%s", out)
		}
	})

	t.Run("same servers named explicitly in --mcp fail closed", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			selection   string
			wantErrSubs []string
		}{
			{name: "policy denied", selection: "ov_denied", wantErrSubs: []string{"ov_denied", "not permitted"}},
			{name: "start failed", selection: "ov_failed", wantErrSubs: []string{"MCP servers failed to start", "ov_failed"}},
			{name: "auth required", selection: "ov_auth", wantErrSubs: []string{"MCP servers need sign-in", "term-llm mcp login --mcp-config " + overlayPath + " ov_auth"}},
			{name: "no tools", selection: "ov_empty", wantErrSubs: []string{"no tools available", "ov_empty"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var feedback bytes.Buffer
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				mgr, err := EnableMCPServersWithFeedback(ctx, tc.selection, engine.NewEngine(nil, engine.NewToolRegistry()), &feedback, &MCPOptions{
					PolicyIdentity: "allowed-agent",
					Overlay:        overlay,
				})
				if mgr != nil {
					mgr.StopAll()
				}
				if err == nil {
					t.Fatalf("expected error for explicit %s", tc.selection)
				}
				for _, sub := range tc.wantErrSubs {
					if !strings.Contains(err.Error(), sub) {
						t.Errorf("error = %q, missing %q", err.Error(), sub)
					}
				}
			})
		}
	})

	t.Run("all best-effort overlay servers failing returns no tools available error", func(t *testing.T) {
		badOverlayPath := writeOverlayJSON(t, map[string]mcp.ServerConfig{
			"bad_a": {Command: filepath.Join(t.TempDir(), "missing-a")},
			"bad_b": {URL: emptyURL},
		})
		badOverlay, err := mcp.ParseConfigOverlay([]string{badOverlayPath}, true)
		must.NoErr(t, err)
		var feedback bytes.Buffer
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		mgr, err := EnableMCPServersWithFeedback(ctx, "", engine.NewEngine(nil, engine.NewToolRegistry()), &feedback, &MCPOptions{
			ImplicitSelection: true,
			Overlay:           badOverlay,
		})
		if mgr != nil {
			mgr.StopAll()
		}
		if err == nil || !strings.Contains(err.Error(), "no tools available") {
			t.Fatalf("expected no tools available error, got %v", err)
		}
		if !strings.Contains(feedback.String(), `warning: MCP server "bad_a" from --mcp-config skipped:`) {
			t.Fatalf("missing warning for bad_a: %s", feedback.String())
		}
	})
}

func TestCheckMCPServerFailuresOverlayAuthHints(t *testing.T) {
	_, _, authURL := newTestOverlayHTTPServers(t)
	mcptest.WriteConfig(t, map[string]mcp.ServerConfig{})

	fileOverlayPath := writeOverlayJSON(t, map[string]mcp.ServerConfig{
		"file_auth": {URL: authURL},
	})
	inlineJSON := `{"mcpServers":{"inline_auth":{"url":"` + authURL + `"}}}`

	t.Run("file overlay non-strict hint includes --mcp-config path", func(t *testing.T) {
		overlay, err := mcp.ParseConfigOverlay([]string{fileOverlayPath}, false)
		must.NoErr(t, err)
		mgr := mcp.NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig())
		defer mgr.StopAll()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		must.NoErr(t, mgr.Enable(ctx, "file_auth"))
		must.NoErr(t, WaitForMCPStartup(ctx, mgr, []string{"file_auth"}, io.Discard, false, 5*time.Second))
		err = CheckMCPServerFailures(mgr, []string{"file_auth"}, io.Discard, false)
		if err == nil || !strings.Contains(err.Error(), "term-llm mcp login --mcp-config "+fileOverlayPath+" file_auth") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("inline JSON overlay hint omits --mcp-config and says inline JSON", func(t *testing.T) {
		overlay, err := mcp.ParseConfigOverlay([]string{inlineJSON}, true)
		must.NoErr(t, err)
		mgr := mcp.NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig())
		defer mgr.StopAll()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		must.NoErr(t, mgr.Enable(ctx, "inline_auth"))
		must.NoErr(t, WaitForMCPStartup(ctx, mgr, []string{"inline_auth"}, io.Discard, false, 5*time.Second))
		err = CheckMCPServerFailures(mgr, []string{"inline_auth"}, io.Discard, false)
		if err == nil {
			t.Fatal("expected auth error")
		}
		if strings.Contains(err.Error(), "--mcp-config") || strings.Contains(err.Error(), authURL) {
			t.Fatalf("inline hint must omit --mcp-config and raw JSON: %v", err)
		}
		if !strings.Contains(strings.ToLower(err.Error()), "inline") {
			t.Fatalf("inline hint must explain inline JSON: %v", err)
		}
	})
}
