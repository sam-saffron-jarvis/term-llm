//go:build !windows

package clibin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestCLIModelListingHonorsCancelAndBoundedPipeWait(t *testing.T) {
	providers := []struct {
		name, binary string
		list         func(context.Context) error
	}{
		{"grok", "grok", func(ctx context.Context) error {
			_, err := NewGrokBinProvider("grok-4", nil).ListModels(ctx)
			return err
		}},
		{"cursor", "cursor-agent", func(ctx context.Context) error {
			_, err := NewCursorBinProvider("auto", map[string]string{"CURSOR_API_KEY": "fake"}).ListModels(ctx)
			return err
		}},
	}

	for _, p := range providers {
		for _, tc := range []struct {
			name   string
			tail   string
			cancel bool
		}{
			{"cancel_while_waiting", "wait", true},
			{"exited_with_pipe_holder", "exit 0", false},
		} {
			t.Run(p.name+"/"+tc.name, func(t *testing.T) {
				binDir := t.TempDir()
				ready := filepath.Join(binDir, "ready")
				t.Setenv("HOME", t.TempDir())
				t.Setenv("XDG_CACHE_HOME", t.TempDir())
				t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

				script := fmt.Sprintf("#!/bin/sh\nsleep 5 &\n: > '%s'\n%s\n", ready, tc.tail)
				must.NoErr(t, os.WriteFile(filepath.Join(binDir, p.binary), []byte(script), 0o755))

				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- p.list(ctx) }()

				if tc.cancel {
					for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
						if _, err := os.Stat(ready); err == nil {
							break
						}
						select {
						case err := <-done:
							t.Fatalf("ListModels returned before fake CLI started: %v", err)
						default:
						}
						if time.Now().After(deadline) {
							t.Fatal("fake CLI did not start")
						}
					}
					cancel()
				}

				select {
				case err := <-done:
					if err == nil {
						t.Fatal("ListModels unexpectedly succeeded")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("ListModels remained blocked on inherited output pipe")
				}
			})
		}
	}
}
