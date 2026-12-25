package chat

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/mcp"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestChatMCPAddRefusedInStrictMode(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	mcpJSONPath := filepath.Join(xdg, "term-llm", "mcp.json")

	overlay, err := mcp.ParseConfigOverlay(nil, true)
	must.NoErr(t, err)
	mgr := mcp.NewUnloadedManager()
	mgr.SetConfigOverlay(overlay)
	must.NoErr(t, mgr.LoadConfig())

	m := newCmdTestModel(&mockStore{})
	m.mcpManager = mgr

	for _, args := range [][]string{{"add", "playwright"}, {"add"}} {
		m.footerMessage = ""
		m.cmdMcp(args)
		if !strings.Contains(m.footerMessage, "--strict-mcp-config") {
			t.Fatalf("cmdMcp(%v) footerMessage = %q, want --strict-mcp-config refusal", args, m.footerMessage)
		}
		if _, err := os.Stat(mcpJSONPath); !os.IsNotExist(err) {
			t.Fatalf("strict /mcp add created or touched %s", mcpJSONPath)
		}
	}
}

func TestChatMCPAddRefusesOverlayServerName(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	mcpJSONPath := filepath.Join(xdg, "term-llm", "mcp.json")

	overlay, err := mcp.ParseConfigOverlay([]string{`{"mcpServers":{"filesystem":{"command":"echo"}}}`}, false)
	must.NoErr(t, err)
	mgr := mcp.NewUnloadedManager()
	mgr.SetConfigOverlay(overlay)
	must.NoErr(t, mgr.LoadConfig())

	m := newCmdTestModel(&mockStore{})
	m.mcpManager = mgr
	m.footerMessage = ""
	m.cmdMcp([]string{"add", "filesystem"})
	if !strings.Contains(m.footerMessage, "--mcp-config") {
		t.Fatalf("footerMessage = %q, want --mcp-config conflict refusal", m.footerMessage)
	}
	if _, err := os.Stat(mcpJSONPath); !os.IsNotExist(err) {
		t.Fatalf("/mcp add of an overlay name wrote %s", mcpJSONPath)
	}
	must.NoErr(t, mgr.LoadConfig(), "reload after refused add")
}

func TestChatOverlaySelectionNeverPersistedToSession(t *testing.T) {
	t.Run("non-strict strips overlay names when persisting", func(t *testing.T) {
		xdg := t.TempDir()
		t.Setenv("XDG_CONFIG_HOME", xdg)
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(`{"servers":{"global_a":{"command":"echo"}}}`), 0o600))
		overlay, err := mcp.ParseConfigOverlay([]string{`{"mcpServers":{"ov_a":{"command":"echo"}}}`}, false)
		must.NoErr(t, err)
		mgr := mcp.NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig())

		store := &mockStore{}
		m := newCmdTestModel(store)
		m.mcpManager = mgr
		m.sess = &session.Session{ID: "s1", MCP: "global_a"}
		m.mcpStr = "global_a"

		m.setMCPServerSelected("ov_a", true)
		if m.mcpStr != "global_a,ov_a" {
			t.Fatalf("active mcpStr = %q, want global_a,ov_a", m.mcpStr)
		}
		if m.sess.MCP != "global_a" {
			t.Fatalf("persisted sess.MCP = %q, want global_a (overlay excluded)", m.sess.MCP)
		}
	})

	t.Run("strict never rewrites stored session MCP", func(t *testing.T) {
		overlay, err := mcp.ParseConfigOverlay([]string{`{"mcpServers":{"ov_a":{"command":"echo"}}}`}, true)
		must.NoErr(t, err)
		mgr := mcp.NewUnloadedManager()
		mgr.SetConfigOverlay(overlay)
		must.NoErr(t, mgr.LoadConfig())

		store := &mockStore{}
		m := newCmdTestModel(store)
		m.mcpManager = mgr
		m.sess = &session.Session{ID: "s1", MCP: "prior_global"}
		m.mcpStr = ""

		m.setMCPServerSelected("ov_a", true)
		if m.mcpStr != "ov_a" {
			t.Fatalf("active mcpStr = %q, want ov_a", m.mcpStr)
		}
		if m.sess.MCP != "prior_global" {
			t.Fatalf("strict mode overwrote sess.MCP = %q, want prior_global", m.sess.MCP)
		}
	})
}

func newOverlayTestManager(t *testing.T, globalJSON string, overlayDoc string, strict bool) *mcp.Manager {
	t.Helper()
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	if globalJSON != "" {
		cfgDir := filepath.Join(xdg, "term-llm")
		must.NoErr(t, os.MkdirAll(cfgDir, 0o755))
		must.NoErr(t, os.WriteFile(filepath.Join(cfgDir, "mcp.json"), []byte(globalJSON), 0o600))
	}
	overlay, err := mcp.ParseConfigOverlay([]string{overlayDoc}, strict)
	must.NoErr(t, err)
	mgr := mcp.NewUnloadedManager()
	mgr.SetConfigOverlay(overlay)
	must.NoErr(t, mgr.LoadConfig())
	return mgr
}

func TestFreshSessionSwitchCarriesActiveOverlayServers(t *testing.T) {
	for _, tc := range []struct {
		name       string
		strict     bool
		baseline   string
		mcpStr     string
		wantStored string
	}{
		{name: "non-strict stores non-overlay selection", mcpStr: "global_a,ov_a", wantStored: "global_a"},
		{name: "strict stores pre-overlay baseline", strict: true, baseline: "global_a", mcpStr: "ov_a", wantStored: "global_a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			global := `{"servers":{"global_a":{"command":"echo"}}}`
			overlayDoc := `{"mcpServers":{"ov_a":{"command":"echo"},"ov_b":{"command":"echo"}}}`
			mgr := newOverlayTestManager(t, global, overlayDoc, tc.strict)

			store := &mockStore{}
			m := newTestChatModel(false)
			m.store = store
			m.mcpManager = mgr
			m.mcpStr = tc.mcpStr
			m.sess = &session.Session{ID: "current", MCP: tc.baseline}
			m.SetStrictMCPBaseline(tc.baseline, false)

			var got SessionSwitchRequest
			m.SetSessionSwitcher(func(request SessionSwitchRequest) (*Model, error) {
				got = request
				return newTestChatModel(false), nil
			})
			_, cmd := m.beginFreshSessionSwitch()
			if _, ok := searchSessionSwitchedMsg(cmd); !ok {
				t.Fatal("fresh switch did not run the switcher")
			}
			if len(got.CarryMCP) != 1 || got.CarryMCP[0] != "ov_a" {
				t.Fatalf("CarryMCP = %v, want [ov_a] (only active overlay servers)", got.CarryMCP)
			}
			if len(store.created) != 1 {
				t.Fatalf("created sessions = %d, want 1", len(store.created))
			}
			if stored := store.created[0].MCP; stored != tc.wantStored {
				t.Fatalf("stored MCP = %q, want %q", stored, tc.wantStored)
			}
		})
	}
}

func TestSetStrictMCPBaselineCorrectsConstructorSession(t *testing.T) {
	mgr := newOverlayTestManager(t, "", `{"mcpServers":{"ov_a":{"command":"echo"}}}`, true)
	store := &mockStore{}
	m := newCmdTestModel(store)
	m.mcpManager = mgr
	m.mcpStr = "ov_a"
	m.sess = &session.Session{ID: "new", MCP: ""}

	m.SetStrictMCPBaseline("global_a", true)
	if m.sess.MCP != "global_a" || store.updated == nil || store.updated.MCP != "global_a" {
		t.Fatalf("constructor session MCP = %q (updated=%v), want global_a persisted", m.sess.MCP, store.updated)
	}
	if got := m.newSessionMCPSelection(); got != "global_a" {
		t.Fatalf("newSessionMCPSelection = %q, want global_a", got)
	}

	store.updated = nil
	resumed := newCmdTestModel(store)
	resumed.mcpManager = mgr
	resumed.sess = &session.Session{ID: "old", MCP: "global_b"}
	resumed.SetStrictMCPBaseline("global_b", false)
	if store.updated != nil {
		t.Fatal("resumed strict session must not be rewritten")
	}
}
