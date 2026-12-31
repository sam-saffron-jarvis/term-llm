package tea

import (
	"io"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"

	"github.com/creack/pty"
)

func countProcFDs(t *testing.T, target string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if link, err := os.Readlink("/proc/self/fd/" + e.Name()); err == nil && link == target {
			n++
		}
	}
	return n
}

func TestExecProcessReleasesInputReader(t *testing.T) {
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("open pseudoterminal: %v", err)
	}
	defer master.Close()
	defer tty.Close()
	before := countProcFDs(t, "anon_inode:[eventpoll]")
	for range 3 {
		model := &testExecModel{cmd: "/bin/true"}
		p := NewProgram(model, WithInput(tty), WithOutput(io.Discard), WithoutSignalHandler())
		if _, err := p.Run(); err != nil {
			t.Fatal(err)
		}
		if model.err != nil {
			t.Fatal(model.err)
		}
	}
	if _, err := tty.Stat(); err != nil {
		t.Fatalf("caller-owned terminal: %v", err)
	}
	if after := countProcFDs(t, "anon_inode:[eventpoll]"); after != before {
		t.Fatalf("epoll descriptors after handoffs: %d, started with %d", after, before)
	}
}

func TestFallbackTTYClosedAfterRun(t *testing.T) {
	if os.Getenv("TEA_FALLBACK_TTY_HELPER") == "1" {
		before := countProcFDs(t, "/dev/tty")
		p := NewProgram(quitImmediatelyModel{}, WithOutput(io.Discard), WithoutSignalHandler())
		if _, err := p.Run(); err != nil {
			t.Fatal(err)
		}
		if after := countProcFDs(t, "/dev/tty"); after != before {
			t.Fatalf("/dev/tty descriptors after Run: %d, started with %d", after, before)
		}
		runtime.KeepAlive(p)
		return
	}
	// Give the child a controlling terminal on fd 3 but leave stdin redirected.
	master, tty, err := pty.Open()
	if err != nil {
		t.Skipf("open pseudoterminal: %v", err)
	}
	defer master.Close()
	defer tty.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFallbackTTYClosedAfterRun$")
	cmd.Env = append(os.Environ(), "TEA_FALLBACK_TTY_HELPER=1")
	cmd.ExtraFiles = []*os.File{tty}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 3}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fallback helper: %v\n%s", err, out)
	}
}
