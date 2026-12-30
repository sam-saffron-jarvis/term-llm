package worktree

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"

	"github.com/term-llm/term-llm/internal/procutil"
)

func runScript(ctx context.Context, dir, script string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return "", err
	}
	defer pr.Close()
	defer pw.Close()

	cmd := exec.Command(shell, "-c", script)
	cmd.Dir = dir
	cmd.Stdout = pw
	cmd.Stderr = pw

	owned, err := procutil.PrepareSurvivingCommand(cmd)
	if err != nil {
		return "", fmt.Errorf("prepare setup script: %w", err)
	}
	defer owned.Close()

	err = owned.Start()
	_ = pw.Close()
	if err != nil {
		return "", err
	}

	var buf bytes.Buffer
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		_, _ = io.Copy(&buf, pr)
	}()

	cancelDone := make(chan struct{})
	stopCancel := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		_ = owned.Signal(syscall.SIGKILL)
		_ = pr.Close()
	})

	waitErr := owned.Wait()
	<-readDone

	canceled := !stopCancel()
	if canceled {
		<-cancelDone
	}
	if canceled && ctx.Err() != nil {
		return buf.String(), ctx.Err()
	}
	return buf.String(), waitErr
}
