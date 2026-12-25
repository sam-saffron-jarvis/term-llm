package session

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestSessionGoalPersistenceRoundTrip(t *testing.T) {
	store := openTestStore(t, ":memory:")

	now := time.Date(2026, 7, 8, 12, 0, 0, 0, time.UTC)
	goal := NewGoal("port /goal", 5000, now)
	goal.TokensUsed = 123
	sess := &Session{
		ID:        "sess-goal",
		Provider:  "mock",
		Model:     "mock-model",
		Mode:      ModeChat,
		Origin:    OriginTUI,
		CreatedAt: now,
		UpdatedAt: now,
		Goal:      goal,
	}
	must.NoErr(t, store.Create(context.Background(), sess), "Create() error")

	got, err := store.Get(context.Background(), sess.ID)
	must.NoErr(t, err, "Get() error")
	if got == nil || got.Goal == nil {
		t.Fatalf("Get() goal = nil")
	}
	if got.Goal.Objective != goal.Objective || got.Goal.TokenBudget != 5000 || got.Goal.TokensUsed != 123 || got.Goal.Status != GoalStatusActive {
		t.Fatalf("round-tripped goal = %+v", got.Goal)
	}

	updated := got.Goal.Clone()
	updated.Status = GoalStatusPaused
	updated.TokensUsed = 456
	must.NoErr(t, store.UpdateGoal(context.Background(), sess.ID, updated), "UpdateGoal() error")
	got, err = store.Get(context.Background(), sess.ID)
	must.NoErr(t, err, "Get() after UpdateGoal error")
	if got.Goal == nil || got.Goal.Status != GoalStatusPaused || got.Goal.TokensUsed != 456 {
		t.Fatalf("updated goal = %+v", got.Goal)
	}

	list, err := store.List(context.Background(), ListOptions{Limit: 10})
	must.NoErr(t, err, "List() error")
	if len(list) != 1 || list[0].Goal == nil || list[0].Goal.Status != GoalStatusPaused {
		t.Fatalf("list goal = %+v", list)
	}
}
