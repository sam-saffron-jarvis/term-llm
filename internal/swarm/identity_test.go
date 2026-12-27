package swarm

import (
	"strings"
	"testing"
)

func TestMemberSuffix(t *testing.T) {
	member := Member{ID: "w01", Agent: "developer", Prompt: "private assignment"}
	for _, tt := range []struct {
		name  string
		tools []Definition
		read  bool
		post  bool
	}{
		{name: "no tools"},
		{name: "explicitly empty", tools: []Definition{}},
		{name: "read only", tools: []Definition{{Name: "board_read"}}, read: true},
		{name: "post only", tools: []Definition{{Name: "board_post"}}, post: true},
		{name: "both", tools: []Definition{{Name: "board_read"}, {Name: "board_post"}}, read: true, post: true},
		{name: "custom only", tools: []Definition{{Name: "counter", Description: "private tool description"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plan := Plan{
				Members: []Member{member, {ID: "w02", Agent: "codebase", Prompt: "private peer task"}},
				Tools:   tt.tools,
				Source:  "private module source",
			}
			got := memberSuffix(member, plan)
			if len(tt.tools) == 0 {
				if got != "" {
					t.Fatalf("independent member received a suffix: %q", got)
				}
				return
			}
			if !strings.Contains(got, `w01 (agent "developer")`) {
				t.Errorf("suffix lacks member identity: %q", got)
			}
			if (tt.read || tt.post) && !strings.Contains(got, "2 members total") {
				t.Errorf("board-equipped suffix lacks roster size: %q", got)
			}
			if strings.Contains(got, "board_read") != tt.read || strings.Contains(got, "board_post") != tt.post {
				t.Errorf("suffix gives incorrect board hints: %q", got)
			}
			if tt.post && !strings.Contains(got, "not secrets or final answers") {
				t.Errorf("board posting hint omits privacy guidance: %q", got)
			}
			for _, marker := range []string{member.Prompt, plan.Members[1].Prompt, plan.Source, "private tool description"} {
				if strings.Contains(got, marker) {
					t.Errorf("suffix exposed non-identity input %q", marker)
				}
			}
		})
	}
}
