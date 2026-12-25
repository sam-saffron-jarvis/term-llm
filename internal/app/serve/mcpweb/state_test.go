package mcpweb

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func TestBuildStateMarksRuntimeProxyServers(t *testing.T) {
	cfg := &mcp.Config{Servers: map[string]mcp.ServerConfig{
		"local":  {Command: "true"},
		"shared": {Command: "true", LinkedDevices: true},
	}}
	cfg.AddProxyServers(map[string]config.ProxyMCPServer{
		"bridge-docs": {URL: "https://docs.example/mcp"},
	})
	manager := mcp.NewManagerWithConfig(cfg)

	resp := BuildState(manager, nil, "bridge-docs,local", "")
	views := make(map[string]ServerView, len(resp.Servers))
	for _, server := range resp.Servers {
		views[server.Name] = server
	}
	local, ok := views["local"]
	if !ok || !local.Configured || local.Proxy || !local.Enabled {
		t.Fatalf("local view = %+v (present %v), want configured enabled non-proxy", local, ok)
	}
	proxy, ok := views["bridge-docs"]
	if !ok || !proxy.Configured || !proxy.Proxy || !proxy.Enabled {
		t.Fatalf("proxy view = %+v (present %v), want configured enabled proxy", proxy, ok)
	}
	if _, ok := views["shared"]; !ok {
		t.Fatal("shared local server missing from owner state")
	}

	w := httptest.NewRecorder()
	WriteSelection(w, manager, nil, "bridge-docs,local,shared", "device-1", "")
	webtest.Status(t, w, http.StatusOK, "WriteSelection")
	var selection struct {
		Servers []linkedMCPServer `json:"servers"`
		Enabled []string          `json:"enabled"`
	}
	must.NoErr(t, json.Unmarshal(w.Body.Bytes(), &selection), "decode linked selection")
	if len(selection.Servers) != 1 || selection.Servers[0].Name != "shared" {
		t.Fatalf("linked servers = %+v, want only the shared local server", selection.Servers)
	}
	if len(selection.Enabled) != 1 || selection.Enabled[0] != "shared" {
		t.Fatalf("linked enabled = %+v, want only shared", selection.Enabled)
	}
	body := w.Body.String()
	if containsProxyBodyField(t, body) {
		t.Fatalf("linked selection leaked proxy details: %s", body)
	}
}

func containsProxyBodyField(t *testing.T, body string) bool {
	t.Helper()
	var fields map[string]json.RawMessage
	must.NoErr(t, json.Unmarshal([]byte(body), &fields), "decode linked selection body")
	var servers []map[string]json.RawMessage
	must.NoErr(t, json.Unmarshal(fields["servers"], &servers), "decode linked servers")
	for _, server := range servers {
		if _, ok := server["proxy"]; ok {
			return true
		}
	}
	return false
}

func TestInstallationReservesBridgeNames(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	h := Handler{ProxyServers: func() map[string]config.ProxyMCPServer {
		return map[string]config.ProxyMCPServer{"docs": {URL: "https://bridge.example/mcp/docs/"}}
	}}
	candidate := mcp.ServerConfig{URL: "https://other.example/mcp", LinkedInstaller: "device"}
	for _, dryRun := range []bool{true, false} {
		w := httptest.NewRecorder()
		h.writeInstallation(w, AddResponse{Name: "docs"}, candidate, dryRun)
		if dryRun {
			var result AddResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil || !result.Exists {
				t.Fatalf("dry run missed Bridge conflict: %s", w.Body)
			}
		} else if w.Code != http.StatusConflict {
			t.Fatalf("installation shadowed Bridge server: %d", w.Code)
		}
	}
	w := httptest.NewRecorder()
	h.writeInstallation(w, AddResponse{Name: "other"}, candidate, false)
	local, err := mcp.LoadConfig()
	if err != nil || w.Code != http.StatusCreated || len(local.Servers) != 1 || local.Servers["other"].URL != candidate.URL {
		t.Fatalf("expected only the non-conflicting local installation: %d, %v", w.Code, err)
	}
}
