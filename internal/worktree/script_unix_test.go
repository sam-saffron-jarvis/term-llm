//go:build !windows

package worktree

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCreateSetupScriptHonorsCancel(t *testing.T) {
	for _, tc := range []struct{ name, script string }{
		{"direct exec", `exec sh -c ': > "$WT_READY"; exec sleep 5'`},
		{"child command", `sh -c ': > "$WT_READY"; exec sleep 5'; echo after`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newGitRepoForWorktreeTest(t)
			ready := filepath.Join(t.TempDir(), "ready")
			t.Setenv("SHELL", "/bin/sh")
			t.Setenv("WT_READY", ready)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := Create(ctx, repo, CreateOptions{Name: "cancel-setup", SetupScript: tc.script})
				done <- err
			}()

			for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
				if _, err := os.Stat(ready); err == nil {
					break
				}
				select {
				case err := <-done:
					t.Fatalf("Create returned before setup started: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("setup script did not start")
				}
			}
			cancel()

			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Create succeeded after cancellation")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Create remained blocked after cancellation")
			}
		})
	}
}

func TestRunScriptDrainsOrdinaryBackgroundChild(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	dir := t.TempDir()
	gateFIFO := filepath.Join(dir, "gate.fifo")
	shellDone := filepath.Join(dir, "shell-done")
	doneFile := filepath.Join(dir, "done")
	must.NoErr(t, syscall.Mkfifo(gateFIFO, 0o600), "mkfifo")

	script := fmt.Sprintf("(cat < %q >/dev/null; printf 'installed\\n'; printf 'ok' > %q) &\n: > %q\n", gateFIFO, doneFile, shellDone)
	type result struct {
		out string
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		out, err := runScript(context.Background(), dir, script)
		resCh <- result{out: out, err: err}
	}()

	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(shellDone); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("setup shell did not finish")
		}
	}
	releaseFIFO(t, gateFIFO)

	select {
	case res := <-resCh:
		must.NoErr(t, res.err, "runScript")
		if strings.TrimSpace(res.out) != "installed" {
			t.Fatalf("output = %q, want %q", res.out, "installed")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runScript did not return after background child finished")
	}
	got, err := os.ReadFile(doneFile)
	must.NoErr(t, err, "read done file")
	if string(got) != "ok" {
		t.Fatalf("done file = %q, want %q", got, "ok")
	}
}

func TestCreateSetupScriptAllowsRedirectedBackgroundSurvivor(t *testing.T) {
	repo := newGitRepoForWorktreeTest(t)
	tmp := t.TempDir()
	gateFIFO := filepath.Join(tmp, "gate.fifo")
	doneFile := filepath.Join(tmp, "done")
	must.NoErr(t, syscall.Mkfifo(gateFIFO, 0o600), "mkfifo")

	t.Setenv("SHELL", "/bin/sh")
	script := fmt.Sprintf("(cat < %q >/dev/null; printf 'up' > %q) >/dev/null 2>&1 &\n", gateFIFO, doneFile)

	_, err := Create(context.Background(), repo, CreateOptions{
		Name:        "redirected-survivor",
		SetupScript: script,
	})
	must.NoErr(t, err, "Create")

	// Release the redirected background child only after Create has returned
	// and cancelled its setup context.
	releaseFIFO(t, gateFIFO)

	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if data, readErr := os.ReadFile(doneFile); readErr == nil && string(data) == "up" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("redirected background setup child did not survive completion")
		}
	}
}

func TestRunScriptCancelAfterShellExit(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	dir := t.TempDir()
	exitFIFO := filepath.Join(dir, "exit.fifo")
	must.NoErr(t, syscall.Mkfifo(exitFIFO, 0o600), "mkfifo")

	shellExited := make(chan error, 1)
	go func() {
		f, err := os.Open(exitFIFO)
		if err != nil {
			shellExited <- err
			return
		}
		defer f.Close()
		_, err = io.ReadAll(f)
		shellExited <- err
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	script := fmt.Sprintf("exec 3>%q\nsleep 5 3>&- &\nexit 0\n", exitFIFO)
	go func() {
		_, err := runScript(ctx, dir, script)
		done <- err
	}()

	select {
	case err := <-shellExited:
		must.NoErr(t, err, "wait for shell exit")
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("setup shell did not exit")
	}
	time.Sleep(25 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("runScript err = %v, want %v", err, context.Canceled)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("runScript remained blocked after post-exit cancellation")
	}
}

func releaseFIFO(t *testing.T, path string) {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		f, err := os.OpenFile(path, os.O_WRONLY, 0)
		if err != nil {
			done <- err
			return
		}
		done <- f.Close()
	}()
	select {
	case err := <-done:
		must.NoErr(t, err, "release FIFO")
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out releasing FIFO %s (background child may have been killed)", path)
	}
}
