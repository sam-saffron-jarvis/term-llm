package cmd

import (
	"bytes"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestVersionCommandAndFlagMatch(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "subcommand", args: []string{"version"}},
		{name: "flag", args: []string{"--version"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stdout bytes.Buffer
			var stderr bytes.Buffer

			rootCmd.SetOut(&stdout)
			rootCmd.SetErr(&stderr)
			rootCmd.SetArgs(tc.args)

			must.NoErr(t, must.ErrOf(rootCmd.ExecuteC()), "ExecuteC() error")

			got := stdout.String()
			want := "term-llm version " + versionString() + "\n"
			if got != want {
				t.Fatalf("stdout = %q, want %q", got, want)
			}
			if stderr.Len() != 0 {
				t.Fatalf("stderr = %q, want empty", stderr.String())
			}
		})
	}
}
