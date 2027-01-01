package swarm

import (
	"encoding/json"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func historyTestPlan() Plan {
	return Plan{
		Tools:   []Definition{{Name: "board_post"}},
		Members: []Member{{ID: "w01", Agent: "developer"}, {ID: "w02", Agent: "codebase"}},
	}
}

func TestBoardHistoryLiveThenFrozen(t *testing.T) {
	var history BoardHistory
	board := NewBoard()
	plan := historyTestPlan()
	finish := history.Start("parent", "  Implement  /inspect tool definitions  ", plan, board)
	plan.Members[0].Agent = "changed" // The registry owns a roster copy.
	summaries := history.Summaries("parent")
	if len(summaries) != 1 {
		t.Fatalf("initial summaries: %+v", summaries)
	}
	initial := summaries[0]
	if !regexp.MustCompile(`^[\w-]{1,160}$`).MatchString(initial.ID) || initial.Label != "Implement /inspect tool definitions" ||
		initial.Workers != 2 || initial.PostCount != 0 || initial.StartedAt <= 0 || initial.EndedAt != 0 {
		t.Fatalf("initial summary: %+v", initial)
	}
	if detail, ok := history.Detail("parent", initial.ID); !ok || detail.Posts == nil || len(detail.Posts) != 0 {
		t.Fatalf("initial detail: %+v, found=%t", detail, ok)
	}
	for _, scope := range []string{"other", "parent/child", ""} {
		if _, found := history.Detail(scope, initial.ID); found || len(history.Summaries(scope)) != 0 {
			t.Fatalf("board visible outside parent session %q", scope)
		}
	}

	_, err := board.Post("system", "internal roster")
	must.NoErr(t, err)
	for i := 1; i <= 202; i++ {
		_, err := board.Post("w01", fmt.Sprintf("post %d", i))
		must.NoErr(t, err)
	}
	_, err = board.Post("w02", "handoff")
	must.NoErr(t, err)
	live, ok := history.Detail("parent", initial.ID)
	if !ok || live.PostCount != 203 || len(live.Posts) != 200 || live.EndedAt != 0 {
		t.Fatalf("live detail summary=%+v posts=%d found=%t", live.SwarmBoardSummary, len(live.Posts), ok)
	}
	for i, post := range live.Posts[:199] {
		if post.ID != i+5 || post.From != "w01" || post.Agent != "developer" || post.Message != fmt.Sprintf("post %d", i+4) || post.CreatedAt <= 0 {
			t.Fatalf("live post %d: %+v", i, post)
		}
	}
	last := live.Posts[199]
	if last.ID != 204 || last.Agent != "codebase" || last.Message != "handoff" || last.CreatedAt <= 0 {
		t.Fatalf("last post: %+v", last)
	}
	if got := history.Summaries("parent")[0]; got != live.SwarmBoardSummary {
		t.Fatalf("live summary = %+v, detail summary = %+v", got, live.SwarmBoardSummary)
	}

	finish()
	live.Posts[199].Message = "mutated live view"
	_, err = board.Post("w01", "after finish")
	must.NoErr(t, err)
	finish()
	frozen, ok := history.Detail("parent", initial.ID)
	if !ok || frozen.PostCount != 203 || frozen.EndedAt < initial.StartedAt || len(frozen.Posts) != 200 || !reflect.DeepEqual(frozen.Posts[199], last) {
		t.Fatalf("frozen detail summary=%+v posts=%d found=%t", frozen.SwarmBoardSummary, len(frozen.Posts), ok)
	}
	frozen.Posts[199].Message = "mutated frozen view"
	again, _ := history.Detail("parent", initial.ID)
	if !reflect.DeepEqual(again.Posts[199], last) {
		t.Fatal("editing a returned detail changed the retained posts")
	}
}

func TestBoardHistoryRetention(t *testing.T) {
	var history BoardHistory
	history.Start("active", "Still running", historyTestPlan(), NewBoard())
	finishLate := history.Start("session", "Finishes last", historyTestPlan(), NewBoard())
	lateID := history.Summaries("session")[0].ID
	finishOldest := history.Start("other", "Finishes first", historyTestPlan(), NewBoard())
	oldestID := history.Summaries("other")[0].ID
	finishOldest()
	var previousNewest string
	for i := range 7 {
		label := fmt.Sprintf("Board %d", i)
		history.Start("session", label, historyTestPlan(), NewBoard())()
		rows := history.Summaries("session")
		if rows[0].Label != label || rows[0].ID == previousNewest || rows[len(rows)-1].ID != lateID {
			t.Fatalf("unexpected summary order: %+v", rows)
		}
		previousNewest = rows[0].ID
	}
	finishLate() // Eviction is based on finish order, not on start order.
	if len(history.Summaries("other")) != 0 {
		t.Fatal("oldest completion was retained across sessions")
	}
	if _, ok := history.Detail("other", oldestID); ok {
		t.Fatal("evicted board is still available by ID")
	}
	if rows := history.Summaries("session"); len(rows) != 8 || rows[7].ID != lateID || rows[7].EndedAt == 0 {
		t.Fatalf("retained finished boards: %+v", rows)
	}
	if rows := history.Summaries("active"); len(rows) != 1 || rows[0].EndedAt != 0 {
		t.Fatalf("active board not preserved: %+v", rows)
	}
}

func TestBoardHistoryCaptureAndLabels(t *testing.T) {
	var history BoardHistory
	history.Start(" \t", "Unscoped", historyTestPlan(), NewBoard())()
	if len(history.Summaries(" \t")) != 0 {
		t.Fatal("captured unscoped board")
	}
	for _, label := range []string{"", "line 1\nline 2", "@developer", strings.Repeat("a", 77)} {
		history.Start("session", label, historyTestPlan(), NewBoard())
		summary := history.Summaries("session")[0]
		if summary.Label != "Swarm" {
			t.Errorf("label %q: got %q, want safe fallback", label, summary.Label)
		}
		detail, _ := history.Detail("session", summary.ID)
		wire, err := json.Marshal(detail)
		must.NoErr(t, err)
		if !strings.Contains(string(wire), `"posts":[]`) || strings.Contains(string(wire), `"ended_at"`) {
			t.Errorf("empty running board wire detail: %s", wire)
		}
	}
}

func TestBoardHistoryConcurrentReadersAndFinish(t *testing.T) {
	var history BoardHistory
	board := NewBoard()
	finish := history.Start("session", "Concurrent", historyTestPlan(), board)
	id := history.Summaries("session")[0].ID
	var wg sync.WaitGroup
	wg.Go(func() {
		for range 40 {
			if _, err := board.Post("w01", "concurrent post"); err != nil {
				t.Error(err)
				return
			}
		}
		finish()
	})
	for range 3 {
		wg.Go(func() {
			for range 40 {
				detail, ok := history.Detail("session", id)
				if !ok || detail.Posts == nil || len(detail.Posts) != detail.PostCount || len(history.Summaries("session")) != 1 {
					t.Errorf("inconsistent detail summary=%+v posts=%d found=%t", detail.SwarmBoardSummary, len(detail.Posts), ok)
					return
				}
			}
			finish()
		})
	}
	wg.Wait()
	if summary := history.Summaries("session")[0]; summary.EndedAt == 0 {
		t.Fatal("board not finished")
	}
}
