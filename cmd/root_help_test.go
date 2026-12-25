package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestWriteRootErrorSanitizesTerminalControls(t *testing.T) {
	var output bytes.Buffer
	writeRootError(&output, fmt.Errorf("remote \x1b[31mfailure\x1b[0m\u009b2J"))

	if got, want := output.String(), "Error: remote failure\n"; got != want {
		t.Fatalf("writeRootError() = %q, want %q", got, want)
	}
}

func TestRootHelpShowsExamplesAtBottom(t *testing.T) {
	var output bytes.Buffer
	oldOutput := rootCmd.OutOrStdout()
	rootCmd.SetOut(&output)
	t.Cleanup(func() { rootCmd.SetOut(oldOutput) })

	must.NoErr(t, rootCmd.Help(), "rootCmd.Help() error")

	help := output.String()
	examplesHeading := "Examples:\n"
	if got := strings.Count(help, examplesHeading); got != 1 {
		t.Fatalf("Examples heading count = %d, want 1\nhelp:\n%s", got, help)
	}
	if examplesAt, flagsAt := strings.Index(help, examplesHeading), strings.Index(help, "Flags:\n"); examplesAt < flagsAt {
		t.Fatalf("Examples appear before flags\nhelp:\n%s", help)
	}
	if !strings.HasSuffix(help, examplesHeading+rootExamples+"\n") {
		t.Fatalf("Examples are not the final help section\nhelp:\n%s", help)
	}
}
