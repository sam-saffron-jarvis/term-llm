package runtime

import (
	"context"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

const TitleMessagePageSize = 80

// LoadTitleMessages keeps title generation bounded while preserving both
// the original request and the latest outcome. GetMessages returns the oldest
// rows, so a prefix alone can omit the only substantive assistant response in a
// tool-heavy session.
func LoadTitleMessages(ctx context.Context, store session.Store, sessionID string) ([]session.Message, error) {
	head, err := store.GetMessages(ctx, sessionID, TitleMessagePageSize, 0)
	if err != nil || len(head) < TitleMessagePageSize {
		return head, err
	}

	var tail []session.Message
	if pager, ok := store.(session.MessagesDescendingPager); ok {
		tail, err = pager.GetMessagesPageDescending(ctx, sessionID, 0, TitleMessagePageSize)
		if err != nil {
			return nil, err
		}
	} else {
		// Compatibility fallback for custom stores without reverse pagination.
		all, allErr := store.GetMessages(ctx, sessionID, 0, 0)
		if allErr != nil {
			return nil, allErr
		}
		if len(all) <= TitleMessagePageSize {
			return all, nil
		}
		tail = all[len(all)-TitleMessagePageSize:]
	}

	messages := make([]session.Message, 0, len(head)+len(tail))
	messages = append(messages, head...)
	messages = append(messages, tail...)
	sort.SliceStable(messages, func(i, j int) bool {
		return messages[i].Sequence < messages[j].Sequence
	})

	merged := messages[:0]
	seen := make(map[int]struct{}, len(messages))
	for _, message := range messages {
		if _, ok := seen[message.Sequence]; ok {
			continue
		}
		seen[message.Sequence] = struct{}{}
		merged = append(merged, message)
	}
	return merged, nil
}

// TitleWindow separates eligibility (new visible prompts since the last title)
// from context (the most recent turns within the optional wall-clock window).
type TitleWindow struct {
	Lookback              time.Duration
	MaxTurns, MinNewTurns int
}

// Leave room for hidden harness rows and at least one previous interaction.
func (w TitleWindow) ScanLimit() int { return max(2, w.MaxTurns, w.MinNewTurns) + 6 }

type titleTurn struct{ prompt, reply session.Message }

// Rows are newest first. Retain only plain text, never file, reasoning or tool
// payloads. A hidden steering prompt must not split the surrounding exchange.
func titleTurns(rows []session.Message) []titleTurn {
	var turns []titleTurn
	var reply session.Message
	for _, row := range rows {
		if row.IsHiddenHarnessPrompt() {
			continue
		}
		var text strings.Builder
		for _, part := range row.Parts {
			if part.Type == core.PartText {
				text.WriteString(part.Text)
			}
		}
		line := session.Message{Role: row.Role, Sequence: row.Sequence, CreatedAt: row.CreatedAt, TextContent: strings.TrimSpace(text.String())}
		switch row.Role {
		case core.RoleAssistant:
			if reply.TextContent == "" {
				reply = line
			}
		case core.RoleUser:
			if line.TextContent == "" && len(turns) == 0 {
				return nil // Don't relabel a media-only turn with the preceding topic.
			}
			if line.TextContent != "" {
				turns = append(turns, titleTurn{line, reply})
			}
			reply = session.Message{}
		}
	}
	return turns
}

func (w TitleWindow) due(turns []titleTurn, basis int) bool {
	if len(turns) == 0 || turns[0].prompt.Sequence <= basis || turns[0].reply.TextContent == "" {
		return false
	}
	if len(turns) >= w.MinNewTurns && turns[w.MinNewTurns-1].prompt.Sequence > basis {
		return true
	}
	if w.Lookback == 0 || len(turns) < 2 {
		return false
	}
	// Measure a real gap before the request, not time since generation, or
	// merely finding one prompt left in a sliding window when a tab reopens.
	previous := turns[1].prompt.CreatedAt
	if turns[1].reply.CreatedAt.After(previous) {
		previous = turns[1].reply.CreatedAt
	}
	return !previous.IsZero() && turns[0].prompt.CreatedAt.Sub(previous) >= w.Lookback
}

// Select returns chronological text ending at the new completed answer.
func (w TitleWindow) Select(rows []session.Message, basis int, now time.Time) []session.Message {
	turns := titleTurns(rows)
	if !w.due(turns, basis) {
		return nil
	}
	cutoff := now.Add(-w.Lookback)
	var excerpt []session.Message
	for _, turn := range turns[:min(len(turns), w.MaxTurns)] {
		if w.Lookback > 0 && (turn.prompt.CreatedAt.Before(cutoff) ||
			(turn.reply.TextContent != "" && turn.reply.CreatedAt.Before(cutoff))) {
			break
		}
		if turn.reply.TextContent != "" {
			excerpt = append(excerpt, turn.reply)
		}
		excerpt = append(excerpt, turn.prompt)
	}
	slices.Reverse(excerpt)
	return excerpt
}
