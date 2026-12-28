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

// SwarmBoardPost is a worker message in the read-only activity view.
type SwarmBoardPost struct {
	ID        int    `json:"id"`
	From      string `json:"from"`
	Agent     string `json:"agent"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"created_at"`
}

type workerPostRef struct {
	id        int
	createdAt int64
}

// Board is the in-memory post history and per-member read cursors for one run.
// Construct it with NewBoard.
type Board struct {
	mu          sync.Mutex
	posts       []Post
	workerPosts []workerPostRef
	cursors     map[string]int
	changed     chan struct{}
	members     []string // Fixed before any member starts.
	inboxes     map[string]*Inbox
}

func NewBoard() *Board {
	return &Board{
		cursors: make(map[string]int),
		changed: make(chan struct{}),
	}
}

// openInboxes enables delivery to members named in a post.
func (b *Board) openInboxes(members []Member) {
	b.inboxes = make(map[string]*Inbox, len(members))
	for _, member := range members {
		b.members = append(b.members, member.ID)
		b.inboxes[member.ID] = &Inbox{member: member.ID}
	}
}

// deliverLocked hands a worker's post to every other member it names and
// reports the outcome for each. Holding the board lock keeps delivery ahead of
// any read of the same post, so markRead cannot miss it.
func (b *Board) deliverLocked(post Post) map[string]string {
	outcome := make(map[string]string)
	for _, name := range mentions(post.Message, b.members) {
		if name != post.From {
			outcome[name] = b.inboxes[name].deliver(post)
		}
	}
	return outcome
}

// Post appends a message attributed to the host-supplied author.
func (b *Board) Post(from, message string) (int, error) {
	id, _, err := b.post(from, message)
	return id, err
}

func (b *Board) post(from, message string) (int, map[string]string, error) {
	if strings.TrimSpace(message) == "" {
		return 0, nil, fmt.Errorf("board message must not be blank")
	}
	if utf8.RuneCountInString(message) > boardMessageLimit {
		return 0, nil, fmt.Errorf("board message must be at most %d characters", boardMessageLimit)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	id := len(b.posts) + 1
	post := Post{ID: id, From: from, Message: message}
	b.posts = append(b.posts, post)
	var delivery map[string]string
	if from != "system" {
		delivery = b.deliverLocked(post)
		b.workerPosts = append(b.workerPosts, workerPostRef{id: id, createdAt: time.Now().UnixMilli()})
	}
	close(b.changed)
	b.changed = make(chan struct{})
	return id, delivery, nil
}

// memberPostCount excludes the host's roster and lifecycle announcements.
func (b *Board) memberPostCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.workerPosts)
}

// workerSnapshot copies up to limit of the newest worker posts in board order
// without advancing any read cursor. A nonpositive limit only returns the count.
func (b *Board) workerSnapshot(limit int) ([]SwarmBoardPost, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := len(b.workerPosts)
	n := min(max(limit, 0), total)
	posts := make([]SwarmBoardPost, n)
	for i, ref := range b.workerPosts[total-n:] {
		post := b.posts[ref.id-1]
		posts[i] = SwarmBoardPost{ID: post.ID, From: post.From, Message: post.Message, CreatedAt: ref.createdAt}
	}
	return posts, total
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
		if inbox := b.inboxes[member]; inbox != nil && len(page.Posts) != 0 {
			inbox.markRead(page.Posts)
		}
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
