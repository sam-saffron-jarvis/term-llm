package swarm

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"testing"
)

func TestBuildPlanCLIHomogeneous(t *testing.T) {
	for _, tc := range []struct {
		name  string
		opts  Options
		agent string
		count int
	}{
		{"defaults", Options{Prompt: "Review the diff"}, "developer", 1},
		{"explicit agent and model", Options{
			Agent:  "codebase",
			Model:  "chatgpt:gpt-6.2-sol-medium",
			Prompt: "Review the diff.\nReport findings.",
			Count:  30,
		}, "codebase", 30},
		{"maximum workers", Options{Prompt: "Review the diff", Count: 128, Concurrency: 128}, "developer", 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := BuildPlan(t.Context(), tc.opts)
			if err != nil {
				t.Fatal(err)
			}
			if len(plan.Members) != tc.count {
				t.Fatalf("got %d members, want %d", len(plan.Members), tc.count)
			}
			for i, got := range plan.Members {
				want := Member{ID: fmt.Sprintf("w%02d", i+1), Agent: tc.agent, Model: tc.opts.Model, Prompt: tc.opts.Prompt}
				if got != want {
					t.Errorf("member %d = %+v, want %+v", i, got, want)
				}
			}
		})
	}
}

func TestBuildPlanCLIRejectsInvalidOptions(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"missing prompt", Options{}},
		{"blank prompt", Options{Prompt: " \n\t"}},
		{"agent path", Options{Prompt: "Review", Agent: "../developer"}},
		{"negative count", Options{Prompt: "Review", Count: -1}},
		{"too many workers", Options{Prompt: "Review", Count: 129}},
		{"negative concurrency", Options{Prompt: "Review", Concurrency: -1}},
		{"concurrency above limit", Options{Prompt: "Review", Concurrency: 129}},
		{"negative max turns", Options{Prompt: "Review", MaxTurns: -1}},
		{"unknown tool", Options{Prompt: "Review", Tools: []string{"not_a_swarm_tool"}}},
		{"duplicate tool", Options{Prompt: "Review", Tools: []string{"board_read", "board_read"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := BuildPlan(t.Context(), tc.opts); err == nil {
				t.Fatalf("BuildPlan accepted invalid options: %+v", tc.opts)
			}
		})
	}
}

func TestBuildPlanRejectsMixedFileAndCLIOptions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.js")
	if _, err := BuildPlan(t.Context(), Options{File: path}); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("file alone: got %v, want file-not-found error", err)
	}
	for _, tc := range []struct {
		name string
		opts Options
	}{
		{"agent", Options{Agent: "developer"}},
		{"prompt", Options{Prompt: "Review"}},
		{"count", Options{Count: 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := tc.opts
			opts.File = path
			if _, err := BuildPlan(t.Context(), opts); err == nil || errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("mixed options: got %v, want a conflict error before loading the file", err)
			}
		})
	}
}

func TestBuildPlanCLIToolSelection(t *testing.T) {
	for _, tc := range []struct {
		name  string
		tools []string
		want  []string
	}{
		{"omitted enables both board tools", nil, []string{"board_read", "board_post"}},
		{"explicit empty disables board", []string{}, nil},
		{"explicit subset enables only requested tool", []string{"board_post"}, []string{"board_post"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := BuildPlan(t.Context(), Options{Prompt: "Review", Tools: tc.tools})
			if err != nil {
				t.Fatal(err)
			}
			got := make([]string, 0, len(plan.Tools))
			for _, def := range plan.Tools {
				got = append(got, def.Name)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("tools = %v, want %v", got, tc.want)
			}
			for _, name := range tc.want {
				if !slices.Contains(got, name) {
					t.Errorf("tools = %v, missing %q", got, name)
				}
			}
		})
	}
}
