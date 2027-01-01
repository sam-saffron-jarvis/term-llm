package swarm

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBoardConcurrentPosts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const workers = 30
		type outcome struct {
			post Post
			err  error
		}
		b := NewBoard()
		start := make(chan struct{})
		posted := make(chan outcome, workers)
		for i := 1; i <= workers; i++ {
			go func() {
				<-start
				from := fmt.Sprintf("w%02d", i)
				message := fmt.Sprintf("report from %s", from)
				id, err := b.Post(from, message)
				posted <- outcome{Post{ID: id, From: from, Message: message}, err}
			}()
		}
		synctest.Wait() // Every writer is at the same start gate.
		close(start)

		want := make(map[int]Post, workers)
		for range workers {
			got := <-posted
			must.NoErr(t, got.err)
			if _, duplicate := want[got.post.ID]; duplicate {
				t.Fatalf("duplicate ID returned by Post: %d", got.post.ID)
			}
			want[got.post.ID] = got.post
		}
		page, err := b.Read(t.Context(), "observer", nil, 0)
		must.NoErr(t, err)
		if len(page.Posts) != workers {
			t.Fatalf("read %d posts, want %d", len(page.Posts), workers)
		}
		for _, got := range page.Posts {
			expected, ok := want[got.ID]
			if !ok || !reflect.DeepEqual(got, expected) {
				t.Fatalf("unexpected post: %+v (want %+v for ID %d)", got, expected, got.ID)
			}
			delete(want, got.ID)
		}
	})
}

func TestBoardWaitingRead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "new post"},
		{name: "cancellation", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				type outcome struct {
					page Page
					err  error
				}
				b := NewBoard()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				done := make(chan outcome, 1)
				go func() {
					page, err := b.Read(ctx, "w01", nil, 5*time.Second)
					done <- outcome{page, err}
				}()
				synctest.Wait()
				select {
				case got := <-done:
					t.Fatalf("read returned before any post or cancellation: %+v", got)
				default:
				}

				want := Post{From: "w02", Message: "ready"}
				if tc.cancel {
					cancel()
				} else {
					id, err := b.Post(want.From, want.Message)
					must.NoErr(t, err)
					want.ID = id
				}

				synctest.Wait() // Wake before the fake clock advances to the poll deadline.
				select {
				case got := <-done:
					if tc.cancel {
						if !errors.Is(got.err, context.Canceled) {
							t.Fatalf("read error = %v, want context.Canceled", got.err)
						}
						return
					}
					must.NoErr(t, got.err)
					if len(got.page.Posts) != 1 || !reflect.DeepEqual(got.page.Posts[0], want) {
						t.Fatalf("read posts = %+v, want [%+v]", got.page.Posts, want)
					}
				default:
					t.Fatal("read did not wake")
				}
			})
		})
	}
}
