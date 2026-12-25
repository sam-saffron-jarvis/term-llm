//go:build !windows

package widgets

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWidgetStartupTimeoutKillsProcessGroup(t *testing.T) {
	original := startupTimeout
	startupTimeout = time.Second
	t.Cleanup(func() { startupTimeout = original })
	dir := t.TempDir()
	entry := &widgetEntry{manifest: &Manifest{
		ID:    fmt.Sprintf("timeout-widget-%d", os.Getpid()),
		Mount: "timeout-widget",
		Dir:   dir,
		// Use an unbound Unix socket rather than racing to reserve a TCP port.
		Command: []string{"sh", "-c", `sleep 60 & printf '%s %s\n' "$$" "$!" > pids; wait`, "$SOCKET"},
	}}
	t.Cleanup(func() { _ = entry.stopProcess() })
	if err := entry.startProcess(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "did not respond within") {
		t.Fatalf("startProcess = %v, want startup timeout", err)
	}

	// Check the actual shell PID: the asynchronous waiter can clear the
	// entry's process pointer at any time after the timeout.
	data, err := os.ReadFile(filepath.Join(dir, "pids"))
	must.NoErr(t, err, "read widget pids")
	var leader, child int
	if _, err := fmt.Sscan(string(data), &leader, &child); err != nil || leader <= 0 || child <= 0 {
		t.Fatalf("invalid widget pids %q: %v", data, err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		leaderAlive, childAlive := processAlive(leader), processAlive(child)
		if !leaderAlive && !childAlive {
			return
		}
		if time.Now().After(deadline) {
			if leaderAlive {
				_ = syscall.Kill(leader, syscall.SIGKILL)
			}
			if childAlive {
				_ = syscall.Kill(child, syscall.SIGKILL)
			}
			t.Fatalf("widget processes survived startup timeout: shell %d alive=%t, child %d alive=%t", leader, leaderAlive, child, childAlive)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func processAlive(pid int) bool {
	if err := syscall.Kill(pid, 0); err != nil {
		return false
	}
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err == nil {
		state := strings.TrimSpace(string(out))
		if state == "" || strings.HasPrefix(state, "Z") {
			return false
		}
	}
	return true
}
