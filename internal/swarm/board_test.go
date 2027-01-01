package swarm

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestBoardOrderedPages(t *testing.T) {
	b := NewBoard()
	checkBoardPage(t, b, "w01", nil, nil, false)

	var want []Post
	for i := 1; i <= 80; i++ {
		post := Post{ID: i, From: "w02", Message: fmt.Sprintf("message %d", i)}
		if i%2 == 0 {
			post.From = "system"
		}
		id, err := b.Post(post.From, post.Message)
		must.NoErr(t, err, "post message")
		if id != post.ID {
			t.Fatalf("post ID = %d, want %d", id, post.ID)
		}
		want = append(want, post)
	}

	checkBoardPage(t, b, "w01", nil, want[:40], true)
	checkBoardPage(t, b, "w01", nil, want[40:], false)
	after := 0
	checkBoardPage(t, b, "w01", &after, want[:40], true) // Replay must not rewind w01 to post 40.
	checkBoardPage(t, b, "w01", nil, nil, false)
	after = 100
	checkBoardPage(t, b, "w02", &after, nil, false) // An empty replay must not skip unseen posts.
	checkBoardPage(t, b, "w02", nil, want[:40], true)
}

func TestBoardExplicitReadAdvancesCursor(t *testing.T) {
	b := NewBoard()
	first := Post{ID: 1, From: "w01", Message: "first"}
	second := Post{ID: 2, From: "w02", Message: "second"}
	_, err := b.Post(first.From, first.Message)
	must.NoErr(t, err)
	_, err = b.Post(second.From, second.Message)
	must.NoErr(t, err)

	// A forward explicit read advances the cursor past the posts it returns.
	after := 1
	checkBoardPage(t, b, "w03", &after, []Post{second}, false)
	checkBoardPage(t, b, "w03", nil, nil, false)
}

func TestBoardRejectsInvalidMessagesAndReads(t *testing.T) {
	b := NewBoard()
	for _, tc := range []struct {
		name    string
		message string
	}{
		{"empty", ""},
		{"whitespace", " \t\n\u2003"},
		{"too many runes", strings.Repeat("界", 1001)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := b.Post("w01", tc.message); err == nil {
				t.Fatal("Post accepted an invalid message")
			}
		})
	}

	message := strings.Repeat("界", 1000)
	id, err := b.Post("w01", message)
	must.NoErr(t, err, "post 1000-rune message")
	if id != 1 {
		t.Fatalf("post ID = %d, want 1 after rejected posts", id)
	}

	negativeAfter := -1
	for _, tc := range []struct {
		name  string
		after *int
		wait  time.Duration
	}{
		{"negative after", &negativeAfter, 0},
		{"negative wait", nil, -time.Millisecond},
		{"too much wait", nil, 5001 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := b.Read(t.Context(), "w02", tc.after, tc.wait); err == nil {
				t.Fatal("Read accepted an invalid argument")
			}
		})
	}
	checkBoardPage(t, b, "w02", nil, []Post{{ID: 1, From: "w01", Message: message}}, false)
}

func checkBoardPage(t *testing.T, b *Board, member string, after *int, want []Post, more bool) {
	t.Helper()
	page, err := b.Read(t.Context(), member, after, 0)
	must.NoErr(t, err, "read board")
	if page.Posts == nil || !equalPosts(page.Posts, want) || page.More != more {
		t.Fatalf("Read(%q, after %v) = %+v, want non-nil posts %v and more=%t", member, after, page, want, more)
	}
}

// equalPosts treats nil and empty alike; callers check for null separately.
func equalPosts(a, b []Post) bool {
	return slices.EqualFunc(a, b, func(x, y Post) bool { return reflect.DeepEqual(x, y) })
}
