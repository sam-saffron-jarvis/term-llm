package swarm

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// parentAuthor is the reserved board author for the agent that launched the swarm.
	parentAuthor = "parent"
	// everyone addresses a parent post to the whole roster.
	everyone = "all"
)

// reservedName reports whether a member may not use name, in any case.
func reservedName(name string) bool {
	return slices.Contains([]string{"system", parentAuthor, everyone}, strings.ToLower(name))
}

type parentSummary struct {
	SwarmBoardSummary
	Status string `json:"status"`
}

type parentPage struct {
	parentSummary
	Posts []SwarmBoardPost `json:"posts"`
	// Cursor is the after value for the next read.
	Cursor int  `json:"cursor"`
	More   bool `json:"more"`
	// Truncated means posts after the requested cursor are no longer retained.
	Truncated bool `json:"truncated,omitempty"`
}

type parentDelivery struct {
	ID       int               `json:"id"`
	Delivery map[string]string `json:"delivery"`
}

// ParentCall runs one of the launching agent's board operations: list, read or
// post. It sees only boards launched by sessionID. An error means nothing changed.
func (h *BoardHistory) ParentCall(sessionID, op string, raw json.RawMessage) (json.RawMessage, error) {
	var result any
	var err error
	switch op {
	case "list":
		if err = decodeCodeObject(raw, map[string]any{}); err == nil {
			result = h.parentList(sessionID)
		}
	case "read":
		var id string
		var after int
		if err = decodeCodeObject(raw, map[string]any{"id": &id, "after": &after}); err == nil {
			result, err = h.parentRead(sessionID, id, after)
		}
	case "post":
		var id, message string
		var to json.RawMessage
		if err = decodeCodeObject(raw, map[string]any{"id": &id, "to": &to, "message": &message}); err == nil {
			result, err = h.parentPost(sessionID, id, to, message)
		}
	default:
		err = errors.New("unknown operation")
	}
	if err != nil {
		return nil, fmt.Errorf("swarm.%s: %w", op, err)
	}
	return json.Marshal(result)
}

func newParentSummary(summary SwarmBoardSummary) parentSummary {
	status := "running"
	if summary.EndedAt != 0 {
		status = "finished"
	}
	return parentSummary{SwarmBoardSummary: summary, Status: status}
}

func (h *BoardHistory) parentList(sessionID string) []parentSummary {
	list := []parentSummary{}
	for _, summary := range h.Summaries(sessionID) {
		list = append(list, newParentSummary(summary))
	}
	return list
}

func (h *BoardHistory) parentRead(sessionID, id string, after int) (parentPage, error) {
	if after < 0 {
		return parentPage{}, errors.New("after must not be negative")
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	entry := h.find(sessionID, id)
	if entry == nil {
		return parentPage{}, unknownSwarm(id)
	}
	posts, summary := entry.posts, entry.summary
	if entry.board != nil {
		// A running board keeps every post, so no reader misses any.
		posts, summary.PostCount = entry.livePosts(entry.board.activityPostCount())
	}
	start, _ := slices.BinarySearchFunc(posts, after+1, func(post SwarmBoardPost, id int) int { return post.ID - id })
	end := min(start+boardPageSize, len(posts))
	page := parentPage{
		parentSummary: newParentSummary(summary),
		Posts:         append([]SwarmBoardPost{}, posts[start:end]...),
		Cursor:        after,
		More:          end < len(posts),
		Truncated:     after < entry.droppedThrough,
	}
	if end > start {
		page.Cursor = posts[end-1].ID
	}
	return page, nil
}

func (h *BoardHistory) parentPost(sessionID, id string, rawTo json.RawMessage, message string) (parentDelivery, error) {
	to, err := parseRecipients(rawTo)
	if err != nil {
		return parentDelivery{}, err
	}
	h.mu.Lock()
	entry := h.find(sessionID, id)
	var board *Board
	if entry != nil {
		board = entry.board
	}
	h.mu.Unlock()
	if entry == nil {
		return parentDelivery{}, unknownSwarm(id)
	}
	if board == nil {
		return parentDelivery{}, fmt.Errorf("swarm %q has finished", id)
	}
	return board.postFromParent(to, message)
}

func unknownSwarm(id string) error {
	return fmt.Errorf("no swarm %q is retained for this session; use swarm.list()", id)
}

// parseRecipients accepts "all" or a nonempty array of member names.
func parseRecipients(raw json.RawMessage) ([]string, error) {
	var one string
	if json.Unmarshal(raw, &one) == nil && one == everyone {
		return []string{everyone}, nil
	}
	var names []string
	if json.Unmarshal(raw, &names) != nil || len(names) == 0 || slices.Contains(names, everyone) {
		return nil, errors.New(`to must be "all" or a nonempty array of member names`)
	}
	return names, nil
}

// postFromParent records a message from the launching agent and queues it for
// each recipient. Unknown recipients reject the whole post.
func (b *Board) postFromParent(to []string, message string) (parentDelivery, error) {
	if err := validateMessage(message); err != nil {
		return parentDelivery{}, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.members) == 0 {
		return parentDelivery{}, errors.New("the swarm is still starting; try again")
	}
	recipients := b.members
	if !slices.Equal(to, []string{everyone}) {
		recipients = nil
		for _, name := range to {
			if b.inboxes[name] == nil {
				return parentDelivery{}, fmt.Errorf("no member is named %q; members are %s", name, strings.Join(b.members, ", "))
			}
			if !slices.Contains(recipients, name) {
				recipients = append(recipients, name)
			}
		}
		to = recipients
	}
	post := b.appendLocked(Post{From: parentAuthor, To: to, Message: message})
	b.parentPosts++
	result := parentDelivery{ID: post.ID, Delivery: make(map[string]string, len(recipients))}
	for _, name := range recipients {
		result.Delivery[name] = b.inboxes[name].deliverFromParent(post)
	}
	return result, nil
}
