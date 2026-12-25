package proxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/app/runtime/mcpstart"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// Exercise both ends of discovery through a tunnel that does not rewrite Host.
// The real Bridge handler rejects a loopback Host before checking the token.
func TestMCPBridgeTermLLMThroughTunnel(t *testing.T) {
	d := newDemoBridge(t, true)
	d.signIn()
	token := d.approve("Tunnel reader")
	var requests atomic.Int32
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/mcp/") {
			requests.Add(1)
		}
		d.service.Load().ServeHTTP(w, r)
	}))
	defer tunnel.Close()
	home := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", home)
	dir := filepath.Join(home, "term-llm")
	must.NoErr(t, os.MkdirAll(dir, 0700))
	yaml := fmt.Sprintf("proxy:\n  url: %s\n  token: %s\n  tag: tunnel\n  providers: [library]\n", tunnel.URL, token)
	must.NoErr(t, os.WriteFile(filepath.Join(dir, "config.yaml"), []byte(yaml), 0600))
	catalogue, err := mcpstart.LoadCatalogue("", io.Discard)
	must.NoErr(t, err)
	server := catalogue.Servers["library"]
	if !server.IsProxy() || server.URL != tunnel.URL+"/mcp/library/" {
		t.Fatalf("unexpected catalogue: %v", catalogue.ServerNames())
	}
	cfg, err := config.LoadWithoutCredentials()
	must.NoErr(t, err)
	load := mcpstart.ProxyLoader(cfg, nil)
	strict := &mcp.ConfigOverlay{Strict: true}
	if _, err := mcpstart.PrepareSelection("", "library", true, io.Discard, load, mcpstart.PrepareOptions{Overlay: strict}); err == nil {
		t.Fatal("strict mode allowed a proxy connection")
	}
	prepared, err := mcpstart.PrepareSelection("", "library", true, io.Discard, load)
	must.NoErr(t, err)
	if prepared.Active != "library" || len(prepared.Manager.EnabledServers()) != 0 || requests.Load() != 0 {
		t.Fatal("discovery or selection preparation started a connection")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	client := mcp.NewClient("library", prepared.Manager.Config().Servers["library"])
	must.NoErr(t, client.Start(ctx))
	defer client.Stop()
	if _, err := client.CallTool(ctx, "read_sample", []byte(`{}`)); err != nil || d.library.reads.Load() != 1 {
		t.Fatalf("read through Bridge: %v", err)
	}
	d.action("remove", map[string]any{"caller": d.state().Approved[0]}, nil)
	if _, err := client.CallTool(ctx, "read_sample", []byte(`{}`)); err == nil || d.library.reads.Load() != 1 {
		t.Fatal("revoked approval still allowed a read")
	}
	if _, err := os.Stat(filepath.Join(dir, "mcp.json")); !os.IsNotExist(err) {
		t.Fatal("discovery should not write mcp.json")
	}
}
