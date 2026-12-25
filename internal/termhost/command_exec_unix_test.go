//go:build unix

package termhost

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/lifecycle"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestRunCommandUsesRealExecutablePathAndPreservesArguments(t *testing.T) {
	dir := t.TempDir()
	logPath := filepath.Join(dir, "capture.log")
	scriptPath := filepath.Join(dir, "bridge")
	script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$LIFECYCLE_TEST_LOG\"\ncat >> \"$LIFECYCLE_TEST_LOG\"\n"
	must.NoErr(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	t.Setenv("LIFECYCLE_TEST_LOG", logPath)
	args := []string{"literal argument", "$(touch should-not-run)", "; echo nope"}
	stdin := []byte("{\"schema_version\":1}\n")
	must.NoErr(t, runCommand(context.Background(), scriptPath, args, stdin), "runCommand")
	got, err := os.ReadFile(logPath)
	must.NoErr(t, err)
	want := strings.Join(args, "\n") + "\n" + string(stdin)
	if string(got) != want {
		t.Fatalf("capture = %q, want %q", got, want)
	}
}

func TestRunCommandCancellationKillsBackgroundDescendant(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "descendant.pid")
	scriptPath := filepath.Join(dir, "bridge")
	script := "#!/bin/sh\nsleep 30 &\necho $! > \"$1\"\nwait\n"
	must.NoErr(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runCommand(ctx, scriptPath, []string{pidPath}, nil)
	}()

	var pidData []byte
	readyDeadline := time.Now().Add(10 * time.Second)
	for len(pidData) == 0 {
		var err error
		pidData, err = os.ReadFile(pidPath)
		if err != nil && !os.IsNotExist(err) {
			t.Fatalf("read descendant pid: %v", err)
		}
		if time.Now().After(readyDeadline) {
			t.Fatal("background descendant did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(ctx.Err(), context.Canceled) || err == nil {
			t.Fatalf("runCommand cancellation = (%v, %v), want canceled context and command error", ctx.Err(), err)
		}
	case <-time.After(time.Second):
		t.Fatal("runCommand did not return after cancellation; descendant likely retained exec resources")
	}

	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	must.NoErr(t, err, "parse descendant pid")
	process, err := os.FindProcess(pid)
	must.NoErr(t, err)
	defer process.Kill()
	deadline := time.Now().Add(time.Second)
	for {
		err = process.Signal(syscall.Signal(0))
		if err != nil || processIsZombie(pid) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background descendant %d survived lifecycle command cancellation", pid)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func processIsZombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	closeParen := strings.LastIndexByte(string(data), ')')
	if closeParen < 0 {
		return false
	}
	fields := strings.Fields(string(data[closeParen+1:]))
	return len(fields) > 0 && fields[0] == "Z"
}

func TestCommandSinkDoesNotInvokeShellForAdversarialContent(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "injected")
	logPath := filepath.Join(dir, "event.json")
	scriptPath := filepath.Join(dir, "bridge")
	script := "#!/bin/sh\ncat > \"$1\"\n"
	must.NoErr(t, os.WriteFile(scriptPath, []byte(script), 0o755))
	sink, err := newCommandSink(config.LifecycleCommandConfig{
		Name:    "adversarial",
		Command: []string{scriptPath, logPath, "; touch " + marker, "$(touch " + marker + ")"},
		Timeout: "5s",
	}, runCommand)
	must.NoErr(t, err)
	event := lifecycle.NewEvent(lifecycle.KindState, 9, time.Date(2026, 8, 29, 0, 0, 0, 0, time.UTC), lifecycle.Metadata{
		Producer: "term-llm", PID: 1, CWD: dir,
	}, lifecycle.Snapshot{State: lifecycle.Blocked, SessionID: "x; touch " + marker, Message: "$(touch " + marker + ")"})
	must.NoErr(t, sink.Send(context.Background(), event))
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("shell injection created marker: %v", err)
	}
	data, err := os.ReadFile(logPath)
	must.NoErr(t, err)
	var decoded lifecycle.Event
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("decode sink event: %v\n%s", err, data)
	}
	if decoded.Message != event.Message || decoded.SessionID != event.SessionID {
		t.Fatalf("decoded event = %#v, want content %#v", decoded, event)
	}
}
