package proxy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

// The admin Debug toggle must survive a proxy restart in both directions.
func TestPayloadDebugToggleSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	admin := filepath.Join(dir, "admin")
	must.NoErr(t, os.WriteFile(admin, []byte(strings.Repeat("a", 64)), 0o600))
	opts := Options{Auth: "token", StateDir: filepath.Join(dir, "state"), AdminTokenFile: admin}
	restart := func(s *Service) *Service {
		t.Helper()
		if s != nil {
			must.NoErr(t, s.Close())
		}
		next, err := Open(opts)
		must.NoErr(t, err)
		t.Cleanup(func() { next.Close() })
		return next
	}
	enabled := func(s *Service) bool {
		t.Helper()
		status, err := s.payloadDebugStatus()
		must.NoErr(t, err)
		return status.Enabled
	}

	s := restart(nil)
	if enabled(s) {
		t.Fatal("fresh proxy started with capture on")
	}
	must.NoErr(t, s.setPayloadDebugEnabled(true))
	if s = restart(s); !enabled(s) {
		t.Fatal("enabled capture was forgotten across restart")
	}
	must.NoErr(t, s.setPayloadDebugEnabled(false))
	if s = restart(s); enabled(s) {
		t.Fatal("disabled capture came back after restart")
	}
}
