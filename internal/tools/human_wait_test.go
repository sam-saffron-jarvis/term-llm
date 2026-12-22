package tools

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
)

// Agents stop keeping their prompts cached while a person is being asked, so
// every prompt has to say so.
func TestPromptsReportThatAPersonIsAsked(t *testing.T) {
	waiting, prompted := 0, 0
	ctx := core.WithHumanWait(t.Context(), func() func() {
		waiting++
		return func() { waiting-- }
	})
	asked := func() {
		prompted++
		if waiting != 1 {
			t.Errorf("%d waits reported during the prompt, want 1", waiting)
		}
	}
	legacy := func(*testing.T) *ApprovalManager {
		mgr := NewApprovalManager(NewToolPermissions())
		mgr.PromptFunc = func(*ApprovalRequest) (ConfirmOutcome, string) { asked(); return ProceedOnce, "" }
		return mgr
	}
	current := func(*testing.T) *ApprovalManager {
		mgr := NewApprovalManager(NewToolPermissions())
		mgr.PromptUIFunc = func(string, bool, bool, string) (ApprovalResult, error) {
			asked()
			return ApprovalResult{Cancelled: true}, nil
		}
		return mgr
	}
	file := filepath.FromSlash("/var/lib/example/file.txt") // Temporary files need no approval.
	for name, run := range map[string]func(t *testing.T){
		"ask_user": func(t *testing.T) {
			ctx := ContextWithAskUserUIFunc(ctx, func(context.Context, []AskUserQuestion) ([]AskUserAnswer, error) { asked(); return nil, nil })
			_, _ = NewAskUserTool().Execute(ctx, json.RawMessage(`{"questions":[{"header":"Pick","question":"Which?","options":[{"label":"A","description":"a"},{"label":"B","description":"b"}]}]}`))
		},
		"handover": func(t *testing.T) {
			ctx := ContextWithHandoverFunc(ctx, func(context.Context, string) (bool, error) { asked(); return false, nil })
			_, _ = (&InitiateHandoverTool{}).Execute(ctx, json.RawMessage(`{"agent":"developer"}`))
		},
		"path": func(t *testing.T) {
			_, _ = current(t).CheckPathApprovalWithContext(ctx, WriteFileToolName, file, "", true)
		},
		"shell": func(t *testing.T) { _, _ = current(t).CheckShellApprovalWithContext(ctx, "rm -rf build", "", nil) },
		"legacy path": func(t *testing.T) {
			_, _ = legacy(t).CheckPathApprovalWithContext(ctx, WriteFileToolName, file, "", true)
		},
		"legacy shell": func(t *testing.T) { _, _ = legacy(t).CheckShellApprovalWithContext(ctx, "rm -rf build", "", nil) },
	} {
		t.Run(name, func(t *testing.T) {
			prompted = 0
			run(t)
			if prompted != 1 || waiting != 0 {
				t.Errorf("prompted %d times, %d waits left open", prompted, waiting)
			}
		})
	}
}
