package tools

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestGoalToolsCreateUpdateGet(t *testing.T) {
	t.Parallel()

	create := NewCreateGoalTool()
	out, err := create.Execute(context.Background(), json.RawMessage(`{"objective":"ship /goal","token_budget":123}`))
	must.NoErr(t, err, "create Execute() error")
	if !strings.Contains(out.Content, "123") {
		t.Fatalf("create output = %q, want budget", out.Content)
	}

	update := NewUpdateGoalTool()
	out, err = update.Execute(context.Background(), json.RawMessage(`{"status":"complete","reason":"done"}`))
	must.NoErr(t, err, "update Execute() error")
	if !strings.Contains(out.Content, "complete") {
		t.Fatalf("update output = %q, want complete", out.Content)
	}

	now := time.Date(2026, 7, 8, 10, 0, 0, 0, time.UTC)
	goal := session.NewGoal("ship /goal", 123, now)
	goal.TokensUsed = 10
	get := NewGetGoalTool(func() *session.Goal { return goal.Clone() })
	out, err = get.Execute(context.Background(), json.RawMessage(`{}`))
	must.NoErr(t, err, "get Execute() error")
	var decoded session.Goal
	if err := json.Unmarshal([]byte(out.Content), &decoded); err != nil {
		t.Fatalf("get output is not goal JSON: %v: %q", err, out.Content)
	}
	if decoded.Objective != "ship /goal" || decoded.TokenBudget != 123 || decoded.TokensUsed != 10 {
		t.Fatalf("decoded goal = %+v", decoded)
	}
}

func TestGoalToolValidation(t *testing.T) {
	t.Parallel()

	if _, err := NewCreateGoalTool().Execute(context.Background(), json.RawMessage(`{"objective":""}`)); err == nil {
		t.Fatal("create_goal with empty objective: expected error")
	}
	if _, err := NewCreateGoalTool().Execute(context.Background(), json.RawMessage(`{"objective":"x","token_budget":-1}`)); err == nil {
		t.Fatal("create_goal with negative budget: expected error")
	}
	if _, err := NewUpdateGoalTool().Execute(context.Background(), json.RawMessage(`{"status":"active"}`)); err == nil {
		t.Fatal("update_goal with invalid status: expected error")
	}
	must.NoErr(t, must.ErrOf(NewUpdateGoalTool().Execute(context.Background(), json.RawMessage(`{"status":"blocked"}`))), "update_goal blocked should be valid")
}
