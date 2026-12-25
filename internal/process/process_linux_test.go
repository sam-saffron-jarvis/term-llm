//go:build linux

package process

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func testRecord(t *testing.T, pid int) Record {
	t.Helper()
	start, err := identity(pid)
	must.NoErr(t, err)
	return Record{PID: pid, Start: start, Instance: "test-instance", BuildID: "test-build", Executable: "/test/term-llm", Phase: "ready"}
}

func TestListCleansDeadAndReusedIdentity(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	root, err := registry()
	must.NoErr(t, err)
	defer root.Close()
	self := testRecord(t, os.Getpid())
	must.NoErr(t, write(root, self))
	records, err := List()
	if err != nil || len(records) != 1 {
		t.Fatalf("live record: %+v, %v", records, err)
	}
	self.Start = "previous-owner"
	must.NoErr(t, write(root, self))
	records, err = List()
	if err != nil || len(records) != 0 {
		t.Fatalf("stale identity: %+v, %v", records, err)
	}
	if _, err := root.Stat(filename(self)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale file retained: %v", err)
	}

	child := exec.Command("sleep", "60")
	must.NoErr(t, child.Start())
	defer child.Process.Kill()
	dead := testRecord(t, child.Process.Pid)
	must.NoErr(t, write(root, dead))
	must.NoErr(t, child.Process.Kill())
	_ = child.Wait()
	records, err = List()
	if err != nil || len(records) != 0 {
		t.Fatalf("dead record: %+v, %v", records, err)
	}
	if _, err := root.Stat(filename(dead)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dead file retained: %v", err)
	}
}

func TestRegistryRejectsUnsafeDirectory(t *testing.T) {
	base := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", base)
	path := filepath.Join(base, "term-llm-processes")
	must.NoErr(t, os.Mkdir(path, 0755))
	must.NoErr(t, os.Chmod(path, 0755))
	if root, err := registry(); err == nil {
		root.Close()
		t.Fatal("accepted nonprivate registry")
	}
	must.NoErr(t, os.Remove(path))
	must.NoErr(t, os.Symlink(t.TempDir(), path))
	if root, err := registry(); err == nil {
		root.Close()
		t.Fatal("accepted symlink registry")
	}
}

func TestPublisherStopDoesNotResurrect(t *testing.T) {
	runtimeDir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	for i := 0; i < 20; i++ {
		p := Start("test", "")
		State("test", "ready", "")
		p.Stop()
		select {
		case <-p.done:
		case <-time.After(3 * time.Second):
			t.Fatal("publisher did not stop")
		}
		if i == 0 {
			if _, err := os.Stat(filepath.Join(runtimeDir, "term-llm-processes")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("short-lived publisher touched registry: %v", err)
			}
		}
		records, err := List()
		if err != nil || len(records) != 0 {
			t.Fatalf("record resurrected after Stop: %+v, %v", records, err)
		}
	}
}

func TestPublisherLifecycle(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	p := Start("test", "")
	defer p.Stop()
	State("test", "ready", "")
	deadline := time.After(3 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		records, err := List()
		must.NoErr(t, err)
		if len(records) == 1 && records[0].Phase == "ready" {
			if records[0].Instance == "" || records[0].BuildID == "" {
				t.Fatalf("incomplete: %+v", records[0])
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("publisher never became discoverable")
		case <-tick.C:
		}
	}
	p.Stop()
	<-p.done
	records, err := List()
	if err != nil || len(records) != 0 {
		t.Fatalf("normal cleanup: %+v %v", records, err)
	}
}

func TestRestartRefusesSelfAndUnsupported(t *testing.T) {
	_, err := RestartWithProgress(context.Background(), Record{PID: os.Getpid(), Phase: "ready"}, true, nil)
	if err == nil {
		t.Fatal("accepted self restart")
	}
	_, err = RestartWithProgress(context.Background(), Record{PID: 123, Phase: "deferred"}, true, nil)
	if err == nil {
		t.Fatal("accepted deferred restart")
	}
}

// This subprocess registers exactly like the executable, then self-execs on
// SIGUSR2. The parent only signals the child it created, never a live service.
func TestProcessRestartHelper(t *testing.T) {
	if os.Getenv("TERM_LLM_TEST_PROCESS_HELPER") != "1" {
		return
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGUSR2)
	p := Start("sandbox", "")
	defer p.Stop()
	State("sandbox", "ready", "")
	<-signals
	State("sandbox", "replacing", "")
	exe, err := os.Executable()
	must.NoErr(t, err)
	must.NoErr(t, syscall.Exec(exe, os.Args, os.Environ()))
}

func TestRestartRealSelfExec(t *testing.T) {
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	child := exec.Command(os.Args[0], "-test.run=^TestProcessRestartHelper$")
	child.Env = append(os.Environ(), "TERM_LLM_TEST_PROCESS_HELPER=1")
	child.Stderr = os.Stderr
	must.NoErr(t, child.Start())
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	deadline := time.After(5 * time.Second)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	var before Record
	for before.PID == 0 {
		records, err := List()
		must.NoErr(t, err)
		for _, r := range records {
			if r.PID == child.Process.Pid && r.Phase == "ready" {
				before = r
			}
		}
		if before.PID != 0 {
			break
		}
		select {
		case <-deadline:
			t.Fatal("child never published ready")
		case <-tick.C:
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var phases []string
	after, err := RestartWithProgress(ctx, before, true, func(phase string) { phases = append(phases, phase) })
	must.NoErr(t, err)
	if len(phases) < 3 || phases[0] != "checking" || phases[1] != "waiting" || phases[len(phases)-1] != "verifying" {
		t.Fatalf("unexpected restart progress: %v", phases)
	}
	if after.PID != before.PID || after.Start != before.Start || after.Instance == before.Instance || after.BuildID != before.BuildID {
		t.Fatalf("bad handoff: before=%+v after=%+v", before, after)
	}
	// The old instance record must not authorize a second signal.
	if _, err := RestartWithProgress(ctx, before, true, nil); err == nil {
		t.Fatal("accepted stale instance")
	}
	// A pidfd/start match alone must not authorize an image that no longer
	// matches the registry (for example, exec into an unrelated program).
	root, err := registry()
	must.NoErr(t, err)
	defer root.Close()
	mismatched := after
	mismatched.BuildID = "different-loaded-image"
	must.NoErr(t, write(root, mismatched))
	if _, err := RestartWithProgress(ctx, mismatched, false, nil); err == nil {
		t.Fatal("signalled a process whose loaded image did not match the record")
	}
	must.NoErr(t, write(root, after))
	t.Logf("same PID %d, new instance %s -> %s, ready", before.PID, before.Instance, after.Instance)
}
