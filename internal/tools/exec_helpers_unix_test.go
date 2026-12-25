//go:build !js && !windows

package tools

import (
	"os/exec"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPrepareToolCommandDetachesControllingTerminal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "true")
	owned, err := prepareToolCommand(cmd)
	must.NoErr(t, err, "prepareToolCommand() error")
	defer owned.Close()

	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatalf("SysProcAttr = %#v, want Setsid enabled", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.Setpgid {
		t.Fatal("Setpgid must not be combined with Setsid")
	}
}
