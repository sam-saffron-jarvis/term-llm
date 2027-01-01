package swarm

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/formatutil"
)

const (
	boardHistoryFinishedLimit = 8
	boardHistoryPostLimit     = 200
)

// SwarmBoardSummary describes one board. A zero EndedAt means it is still running.
// Times are Unix milliseconds.
type SwarmBoardSummary struct {
	ID        string `json:"id"`
	Label     string `json:"label"`
	Workers   int    `json:"workers"`
	PostCount int    `json:"post_count"`
	StartedAt int64  `json:"started_at"`
	EndedAt   int64  `json:"ended_at,omitempty"`
}

// SwarmBoardDetail includes the latest worker and parent posts in chronological order.
type SwarmBoardDetail struct {
	SwarmBoardSummary
	Posts []SwarmBoardPost `json:"posts"`
}

// BoardHistory tracks active boards and a bounded history of finished boards.
// Its zero value is ready to use.
type BoardHistory struct {
	mu       sync.Mutex
	entries  []*boardHistoryEntry // oldest start first
	finished []string             // oldest finish first, across all sessions
}

type boardHistoryEntry struct {
	summary   SwarmBoardSummary
	sessionID string
	board     *Board
	agents    map[string]string
	posts     []SwarmBoardPost
	// droppedThrough is the newest post ID a finished board no longer retains.
	droppedThrough int
}

// Start tracks a board and returns an idempotent finish
// callback. The callback freezes the latest posts and releases the live board.
func (h *BoardHistory) Start(sessionID, label string, plan Plan, board *Board) func() {
	if strings.TrimSpace(sessionID) == "" || board == nil {
		return func() {}
	}
	id := board.id
	agents := make(map[string]string, len(plan.Members))
	for _, member := range plan.Members {
		agents[member.ID] = member.Agent
	}

	h.mu.Lock()
	h.entries = append(h.entries, &boardHistoryEntry{
		sessionID: sessionID,
		board:     board,
		agents:    agents,
		summary: SwarmBoardSummary{
			ID:        id,
			Label:     cmp.Or(formatutil.SingleLineDisplayLabel(label), "Swarm"),
			Workers:   len(plan.Members),
			StartedAt: time.Now().UnixMilli(),
		},
	})
	h.mu.Unlock()
	return func() { h.finish(sessionID, id) }
}

func (h *BoardHistory) finish(sessionID, id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.find(sessionID, id)
	if entry == nil || entry.board == nil {
		return
	}
	entry.posts, entry.summary.PostCount = entry.livePosts(boardHistoryPostLimit + 1)
	if extra := len(entry.posts) - boardHistoryPostLimit; extra > 0 {
		entry.droppedThrough = entry.posts[extra-1].ID
		entry.posts = slices.Clone(entry.posts[extra:])
	}
	entry.summary.EndedAt = max(time.Now().UnixMilli(), entry.summary.StartedAt)
	entry.board, entry.agents = nil, nil
	h.finished = append(h.finished, id)
	if len(h.finished) > boardHistoryFinishedLimit {
		oldest := h.finished[0]
		h.finished = slices.Delete(h.finished, 0, 1)
		h.entries = slices.DeleteFunc(h.entries, func(entry *boardHistoryEntry) bool { return entry.summary.ID == oldest })
	}
}

// Summaries returns the matching boards, newest start first.
func (h *BoardHistory) Summaries(sessionID string) []SwarmBoardSummary {
	h.mu.Lock()
	defer h.mu.Unlock()
	var summaries []SwarmBoardSummary
	for _, entry := range slices.Backward(h.entries) {
		if entry.sessionID != sessionID {
			continue
		}
		summary := entry.summary
		if entry.board != nil {
			summary.PostCount = entry.board.activityPostCount()
		}
		summaries = append(summaries, summary)
	}
	return summaries
}

// Detail returns a detached view of the matching board and its posts.
func (h *BoardHistory) Detail(sessionID, id string) (SwarmBoardDetail, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.find(sessionID, id)
	if entry == nil {
		return SwarmBoardDetail{}, false
	}
	detail := SwarmBoardDetail{SwarmBoardSummary: entry.summary}
	if entry.board == nil {
		detail.Posts = slices.Clone(entry.posts)
	} else {
		detail.Posts, detail.PostCount = entry.livePosts(boardHistoryPostLimit)
	}
	return detail, true
}

func (h *BoardHistory) find(sessionID, id string) *boardHistoryEntry {
	for _, entry := range h.entries {
		if entry.sessionID == sessionID && entry.summary.ID == id {
			return entry
		}
	}
	return nil
}

func (e *boardHistoryEntry) livePosts(limit int) ([]SwarmBoardPost, int) {
	posts, total := e.board.activitySnapshot(limit)
	for i := range posts {
		posts[i].Agent = e.agents[posts[i].From]
	}
	return posts, total
}
