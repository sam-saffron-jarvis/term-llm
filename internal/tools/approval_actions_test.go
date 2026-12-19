package tools

import (
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestApprovalGovernedClassifiesBuiltins(t *testing.T) {
	tests := []struct {
		name     string
		governed bool
	}{
		{ReadFileToolName, true},
		{WriteFileToolName, true},
		{EditFileToolName, true},
		{UnifiedDiffToolName, true},
		{ShellToolName, true},
		{GrepToolName, true},
		{GlobToolName, true},
		{ViewImageToolName, true},
		{ShowMediaToolName, true},
		{ShowImageToolName, true},
		{ImageGenerateToolName, true},
		{RunAgentScriptToolName, false},
		{CodeModeToolName, false},
		{CodeExecToolName, false},
		{CodeWaitToolName, false},
		{CodeCancelToolName, false},
		{UIGetSourceToolName, true},
		{SpawnAgentToolName, true},
		{QueueAgentToolName, true},
		{ManageWorkspaceToolName, true},
		{AskUserToolName, false},
		{UpdatePlanToolName, false},
		{WaitAgentToolName, false},
		{AwaitAgentsToolName, false},
		{ContinueAgentToolName, false},
		{CancelAgentToolName, false},
		{ListAgentsToolName, false},
		{ActivateSkillToolName, false},
		{SearchSkillsToolName, false},
		{SessionDirectoryToolName, false},
		{GetGoalToolName, false},
		{core.WebSearchToolName, false},
		{core.ReadURLToolName, false},
	}
	for _, test := range tests {
		if got := ApprovalGoverned(test.name); got != test.governed {
			t.Errorf("ApprovalGoverned(%q) = %v, want %v", test.name, got, test.governed)
		}
	}
}

func TestApprovalGovernedTreatsUnknownToolsAsGoverned(t *testing.T) {
	// A name alone cannot establish that a custom tool bypasses local approvals.
	for _, name := range []string{"my_custom_tool", "mcp__github__search", "skill_script"} {
		if !ApprovalGoverned(name) {
			t.Errorf("ApprovalGoverned(%q) = false, want true for an unknown tool", name)
		}
	}
}

func TestAnyApprovalGoverned(t *testing.T) {
	if AnyApprovalGoverned(nil) {
		t.Fatal("no tools must not be governed")
	}
	if AnyApprovalGoverned([]string{AskUserToolName, ActivateSkillToolName, UpdatePlanToolName}) {
		t.Fatal("approval-free tool sets must not be governed")
	}
	if !AnyApprovalGoverned([]string{AskUserToolName, ShellToolName}) {
		t.Fatal("a shell tool is approval-governed")
	}
	if !AnyApprovalGoverned([]string{"custom_tool"}) {
		t.Fatal("an unknown custom tool is approval-governed")
	}
}
