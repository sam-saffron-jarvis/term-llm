package mcp

import (
	"os"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestDisposeInstallersRemovesOnlyDeviceOwnedConnections(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	must.NoErr(t, DisposeInstallers("nobody"))
	path, err := DefaultConfigPath()
	must.NoErr(t, err)
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("no-op disposal wrote config: %v", err)
	}
	must.NoErr(t, UpdateConfig(func(cfg *Config) error {
		cfg.AddServer("host", ServerConfig{Type: "http", URL: "https://host.example/mcp", LinkedDevices: true})
		cfg.AddServer("mine", ServerConfig{Type: "http", URL: "https://remote.example/mcp", LinkedInstaller: "device-a"})
		cfg.AddServer("theirs", ServerConfig{Type: "http", URL: "https://remote.example/mcp", LinkedInstaller: "device-b"})
		return nil
	}))
	cfg, err := LoadConfig()
	must.NoErr(t, err)
	bound := NewClient("mine", cfg.Servers["mine"]) // e.g. a session with stale config
	must.NoErr(t, linkedInstallCurrent("mine", cfg.Servers["mine"], bound.oauthCoordinator), "current installation rejected")

	must.NoErr(t, DisposeInstallers("device-a"))
	after, err := LoadConfig()
	must.NoErr(t, err)
	if _, ok := after.Servers["mine"]; ok || len(after.Servers) != 2 {
		t.Fatalf("servers after disposal: %v", after.ServerNames())
	}
	if _, err := bound.createHTTPTransport(); err == nil {
		t.Fatal("client bound before disposal could still connect")
	}
	if _, err := NewClient("mine", cfg.Servers["mine"]).createHTTPTransport(); err == nil {
		t.Fatal("stale config revived a disposed installation")
	}
	must.NoErr(t, must.ErrOf(NewClient("theirs", after.Servers["theirs"]).createHTTPTransport()), "another device's installation")
}
