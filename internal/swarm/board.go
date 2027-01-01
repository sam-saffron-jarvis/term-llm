package swarm

import (
	"context"
	"crypto/rand"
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

// SwarmBoardPost is a worker or parent message, without automatic system posts.
// Agent is empty and To is set only when the parent wrote it.
type SwarmBoardPost struct {
	ID        int      `json:"id"`
	From      string   `json:"from"`
	Agent     string   `json:"agent"`
	To        []string `json:"to,omitempty"`
	Message   string   `json:"message"`
	CreatedAt int64    `json:"created_at"`
}

type activityPostRef struct {
	id        int
	createdAt int64
}

// Board is the in-memory post history and per-member read cursors for one run.
// Construct it with NewBoard.
type Board struct {
	id            string // Identifies the run in the activity view and its receipt.
	mu            sync.Mutex
	posts         []Post
	activityPosts []activityPostRef // Worker and parent posts.
	parentPosts   int
	cursors       map[string]int
	changed       chan struct{}
	members       []string // Fixed before any member starts.
	inboxes       map[string]*Inbox
}

func NewBoard() *Board {
	return &Board{
		id:      "swarm_" + rand.Text(),
		cursors: make(map[string]int),
		changed: make(chan struct{}),
	}
}

// openInboxes enables delivery to members named in a post.
func (b *Board) openInboxes(members []Member) {
	b.mu.Lock() // The parent can already reach this board.
	defer b.mu.Unlock()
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
	if err := validateMessage(message); err != nil {
		return 0, nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	post := b.appendLocked(Post{From: from, Message: message})
	var delivery map[string]string
	if from != "system" {
		delivery = b.deliverLocked(post)
	}
	return post.ID, delivery, nil
}

func validateMessage(message string) error {
	if strings.TrimSpace(message) == "" {
		return fmt.Errorf("board message must not be blank")
	}
	if utf8.RuneCountInString(message) > boardMessageLimit {
		return fmt.Errorf("board message must be at most %d characters", boardMessageLimit)
	}
	return nil
}

// appendLocked assigns the next ID to post and wakes waiting readers.
func (b *Board) appendLocked(post Post) Post {
	post.ID = len(b.posts) + 1
	b.posts = append(b.posts, post)
	if post.From != "system" {
		b.activityPosts = append(b.activityPosts, activityPostRef{id: post.ID, createdAt: time.Now().UnixMilli()})
	}
	close(b.changed)
	b.changed = make(chan struct{})
	return post
}

// memberPostCount excludes parent posts and the host's roster and lifecycle announcements.
func (b *Board) memberPostCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.activityPosts) - b.parentPosts
}

func (b *Board) activityPostCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.activityPosts)
}

// activitySnapshot copies up to limit of the newest worker and parent posts in board order
// without advancing any read cursor. A nonpositive limit only returns the count.
func (b *Board) activitySnapshot(limit int) ([]SwarmBoardPost, int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	total := len(b.activityPosts)
	n := min(max(limit, 0), total)
	posts := make([]SwarmBoardPost, n)
	for i, ref := range b.activityPosts[total-n:] {
		post := b.posts[ref.id-1]
		posts[i] = SwarmBoardPost{ID: post.ID, From: post.From, To: post.To, Message: post.Message, CreatedAt: ref.createdAt}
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
