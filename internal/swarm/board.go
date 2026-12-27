package swarm

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	boardPageSize     = 40
	boardMessageLimit = 1000
	boardWaitLimit    = 5 * time.Second
)

// Board is the in-memory post history and per-member read cursors for one run.
// Construct it with NewBoard.
type Board struct {
	mu      sync.Mutex
	posts   []Post
	cursors map[string]int
	changed chan struct{}
}

func NewBoard() *Board {
	return &Board{
		cursors: make(map[string]int),
		changed: make(chan struct{}),
	}
}

// Post appends a message attributed to the host-supplied author.
func (b *Board) Post(from, message string) (int, error) {
	if strings.TrimSpace(message) == "" {
		return 0, fmt.Errorf("board message must not be blank")
	}
	if utf8.RuneCountInString(message) > boardMessageLimit {
		return 0, fmt.Errorf("board message must be at most %d characters", boardMessageLimit)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	id := len(b.posts) + 1
	b.posts = append(b.posts, Post{ID: id, From: from, Message: message})
	close(b.changed)
	b.changed = make(chan struct{})
	return id, nil
}

// Read returns posts after the explicit ID or the member's implicit cursor.
func (b *Board) Read(ctx context.Context, member string, after *int, wait time.Duration) (Page, error) {
	if after != nil && *after < 0 {
		return Page{}, fmt.Errorf("board read after must be nonnegative")
	}
	if wait < 0 || wait > boardWaitLimit {
		return Page{}, fmt.Errorf("board read wait must be between 0 and %d milliseconds", boardWaitLimit.Milliseconds())
	}

	var timeout <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		if err := ctx.Err(); err != nil {
			return Page{}, err
		}
		page, changed := b.readPage(member, after)
		if len(page.Posts) != 0 || wait == 0 {
			return page, nil
		}
		// Check the deadline before waiting again: posts before an explicit
		// future offset can wake us without making any messages readable.
		select {
		case <-timeout:
			return page, ctx.Err()
		default:
		}
		select {
		case <-changed:
		case <-timeout:
			return page, ctx.Err()
		case <-ctx.Done():
			return Page{}, ctx.Err()
		}
	}
}

// Capture the notification channel with the snapshot so a post can't be lost
// between checking for new messages and starting to wait.
func (b *Board) readPage(member string, after *int) (Page, <-chan struct{}) {
	b.mu.Lock()
	defer b.mu.Unlock()
	page := Page{Posts: []Post{}}
	start := b.cursors[member]
	if after != nil {
		start = *after
	}
	if start < len(b.posts) {
		end := start + min(boardPageSize, len(b.posts)-start)
		page.Posts = append(page.Posts, b.posts[start:end]...)
		page.More = end < len(b.posts)
		// IDs start at 1, so end is also the last returned post's ID.
		b.cursors[member] = max(b.cursors[member], end)
	}
	return page, b.changed
}
