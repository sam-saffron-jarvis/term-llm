//go:build !windows

package oncomplete

import (
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunCaptureUsesPOSIXShDespiteFishShell(t *testing.T) {
	t.Setenv("SHELL", "/bin/fish")
	result, err := RunCapture("printf 'posix-hook'", "")
	must.NoErr(t, err, "RunCapture")
	if result.Stdout != "posix-hook" {
		t.Fatalf("stdout = %q, want posix-hook", result.Stdout)
	}
}
