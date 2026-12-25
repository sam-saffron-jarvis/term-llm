//go:build !windows

package config

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestResolveCommandUsesPOSIXShDespiteFishShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/fish")
	out, err := resolveCommand("printf 'posix-ok'")
	must.NoErr(t, err, "resolveCommand")
	if out != "posix-ok" {
		t.Fatalf("resolveCommand output = %q, want posix-ok", out)
	}
}
