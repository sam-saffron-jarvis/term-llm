package swarm

import (
	"reflect"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBoardWorkerSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBoard()
		if posts, total := b.activitySnapshot(1); posts == nil || len(posts) != 0 || total != 0 {
			t.Fatalf("empty board snapshot = %+v, %d", posts, total)
		}
		raw := []Post{
			{ID: 1, From: "system", Message: "roster"},
			{ID: 2, From: "w01", Message: "first"},
			{ID: 3, From: "system", Message: "worker exited"},
			{ID: 4, From: "w02", Message: "second"},
			{ID: 5, From: "w03", Message: "third"},
			{ID: 6, From: "system", Message: "worker exited"},
		}
		var workers []SwarmBoardPost
		for _, p := range raw {
			_, err := b.Post(p.From, p.Message)
			must.NoErr(t, err)
			if p.From != "system" {
				workers = append(workers, SwarmBoardPost{ID: p.ID, From: p.From, Message: p.Message, CreatedAt: time.Now().UnixMilli()})
			}
			if p.ID == 2 {
				checkBoardPage(t, b, "w01", nil, raw[:2], false)
			}
			synctest.Sleep(time.Millisecond)
		}
		_, err := b.Post("w01", " ")
		if err == nil {
			t.Fatal("Post accepted a blank message")
		}
		for _, limit := range []int{-1, 0, 1, 2, 3, 4} {
			posts, total := b.activitySnapshot(limit)
			want := workers[len(workers)-min(max(limit, 0), len(workers)):]
			if posts == nil || !reflect.DeepEqual(posts, want) || total != len(workers) {
				t.Fatalf("activitySnapshot(%d) = %+v, %d; want %+v, %d", limit, posts, total, want, len(workers))
			}
			if len(posts) != 0 {
				posts[len(posts)-1].Message = "snapshot-only edit"
			}
		}
		if got := b.memberPostCount(); got != len(workers) {
			t.Fatalf("memberPostCount() = %d, want %d", got, len(workers))
		}
		checkBoardPage(t, b, "w01", nil, raw[2:], false)
		checkBoardPage(t, b, "w02", nil, raw, false)
	})
}

func TestBoardWorkerSnapshotConcurrent(t *testing.T) {
	const count, limit = 128, 5
	b := NewBoard()
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		<-start
		for range count {
			for _, from := range []string{"system", "w01"} {
				if _, err := b.Post(from, "message"); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	for range 3 {
		wg.Go(func() {
			<-start
			for range count {
				posts, total := b.activitySnapshot(limit)
				if len(posts) != min(limit, total) {
					t.Errorf("got %d posts with total %d and limit %d", len(posts), total, limit)
					return
				}
				for i, post := range posts {
					if want := 2 * (total - len(posts) + i + 1); post.ID != want || post.From != "w01" {
						t.Errorf("got %+v, want worker post with ID %d", post, want)
						return
					}
				}
			}
		})
	}
	close(start)
	wg.Wait()
	if got := b.memberPostCount(); got != count {
		t.Fatalf("memberPostCount() = %d, want %d", got, count)
	}
}
