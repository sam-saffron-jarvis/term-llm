//go:build !js && !windows

package procutil

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestPrepareCommandDetachesControllingTerminal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "true")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setsid {
		t.Fatalf("SysProcAttr = %#v, want Setsid enabled", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.Setpgid {
		t.Fatal("Setpgid must not be combined with Setsid")
	}
}

func TestPrepareCommandProcessGroupPreservesControllingTerminal(t *testing.T) {
	cmd := exec.Command("sh", "-c", "true")
	owned, err := PrepareCommandProcessGroup(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("SysProcAttr = %#v, want Setpgid enabled", cmd.SysProcAttr)
	}
	if cmd.SysProcAttr.Setsid {
		t.Fatal("credential-capable process group must not detach its terminal")
	}
}

func TestCommandRunAndOutput(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf hello")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	out, err := owned.Output()
	if err != nil || string(out) != "hello" {
		t.Fatalf("Output = %q, %v", out, err)
	}
}

func TestCommandCloseKillsProcessGroup(t *testing.T) {
	pidFile := t.TempDir() + "/child.pid"
	cmd := exec.Command("sh", "-c", "sleep 60 & echo $! > "+pidFile+"; sleep 60")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	must.NoErr(t, owned.Start())
	waitDone := make(chan error, 1)
	go func() { waitDone <- owned.Wait() }()
	pid := waitForPIDFile(t, pidFile)
	must.NoErr(t, owned.Close())
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait hung after Close")
	}
	if processAlive(pid) {
		t.Fatalf("child %d survived Close", pid)
	}
}

func TestCommandContextCancellationReapsGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 60 & wait")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	must.NoErr(t, owned.Start())
	waitDone := make(chan error, 1)
	go func() { waitDone <- owned.Wait() }()
	cancel()
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Wait hung after context cancellation")
	}
}

func waitForPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil {
			pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
			if err == nil {
				return pid
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pid file %s not written", path)
	return 0
}

func processAlive(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	state := strings.TrimSpace(string(out))
	return state != "" && !strings.HasPrefix(state, "Z")
}

func TestCommandCloseBeforeStartCreatesNoProcess(t *testing.T) {
	cmd := exec.Command("sh", "-c", "sleep 30")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	must.NoErr(t, owned.Close())
	if err := owned.Start(); !errors.Is(err, ErrCommandClosed) {
		t.Fatalf("Start after Close = %v, want ErrCommandClosed", err)
	}
	if cmd.Process != nil {
		t.Fatal("Start after Close created an OS process")
	}
}

func TestCommandConcurrentStartAndCloseDoesNotLeak(t *testing.T) {
	for i := 0; i < 20; i++ {
		cmd := exec.Command("sh", "-c", "sleep 30")
		owned, err := PrepareCommand(cmd)
		must.NoErr(t, err)
		startDone := make(chan error, 1)
		go func() { startDone <- owned.Start() }()
		closeDone := make(chan struct{})
		go func() {
			_ = owned.Close()
			close(closeDone)
		}()
		startErr := <-startDone
		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			t.Fatal("Close hung during Start")
		}
		if startErr == nil {
			_ = owned.Wait()
		}
	}
}

func TestCommandCancelAfterExitPreservesErrProcessDone(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", "exit 0")
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	must.NoErr(t, owned.Start())
	must.NoErr(t, owned.Wait(), "Wait")
	if err := cmd.Cancel(); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("Cancel after exit = %v, want os.ErrProcessDone", err)
	}
	must.NoErr(t, owned.Close(), "Close after exit")
}

func TestCommandOutputMatchesExecPreconfiguredStreams(t *testing.T) {
	cmd := exec.Command("sh", "-c", "printf out")
	cmd.Stdout = &bytes.Buffer{}
	owned, err := PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	if _, err := owned.Output(); err == nil || !strings.Contains(err.Error(), "Stdout already set") {
		t.Fatalf("Output with preset Stdout = %v", err)
	}

	var stderr bytes.Buffer
	cmd = exec.Command("sh", "-c", "echo visible >&2; exit 3")
	cmd.Stderr = &stderr
	owned, err = PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	if _, err := owned.Output(); err == nil {
		t.Fatal("Output unexpectedly succeeded")
	}
	if stderr.String() != "visible\n" {
		t.Fatalf("preset stderr = %q", stderr.String())
	}

	cmd = exec.Command("sh", "-c", "echo captured >&2; exit 3")
	owned, err = PrepareCommand(cmd)
	must.NoErr(t, err)
	defer owned.Close()
	_, err = owned.Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(string(exitErr.Stderr), "captured") {
		t.Fatalf("ExitError.Stderr = %q, err = %v", exitErrStderr(exitErr), err)
	}
}

func exitErrStderr(err *exec.ExitError) string {
	if err == nil {
		return ""
	}
	return string(err.Stderr)
}

func TestPrepareSurvivingCommandClosePreservesDescendantsAndSignalKillsGroup(t *testing.T) {
	dir := t.TempDir()
	gateFIFO := dir + "/gate.fifo"
	doneFile := dir + "/survived"
	must.NoErr(t, syscall.Mkfifo(gateFIFO, 0o600))

	cmd := exec.Command("sh", "-c", `(cat < "$1" >/dev/null; printf ok > "$2") >/dev/null 2>&1 &`, "sh", gateFIFO, doneFile)
	owned, err := PrepareSurvivingCommand(cmd)
	must.NoErr(t, err)
	must.NoErr(t, owned.Run())
	must.NoErr(t, owned.Close())

	released := make(chan error, 1)
	go func() {
		f, openErr := os.OpenFile(gateFIFO, os.O_WRONLY, 0)
		if openErr != nil {
			released <- openErr
			return
		}
		released <- f.Close()
	}()
	select {
	case err := <-released:
		must.NoErr(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("surviving descendant did not stay open after Close")
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if data, readErr := os.ReadFile(doneFile); readErr == nil && string(data) == "ok" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("surviving descendant did not complete after Close")
		}
	}

	cmd2 := exec.Command("sh", "-c", "sleep 5 & wait")
	owned2, err := PrepareSurvivingCommand(cmd2)
	must.NoErr(t, err)
	defer owned2.Close()
	must.NoErr(t, owned2.Start())
	waitDone := make(chan error, 1)
	go func() { waitDone <- owned2.Wait() }()
	must.NoErr(t, owned2.Signal(syscall.SIGKILL))
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Wait hung after Signal(SIGKILL)")
	}
}
