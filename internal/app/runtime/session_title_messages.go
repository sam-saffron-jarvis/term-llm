package runtime

import (
	"context"
	"sort"
	"strings"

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

// RecentTitleExchange requires two new, visible requests and a subsequent
// answer. Rows are newest first; never forward attachments or tool payloads.
func RecentTitleExchange(rows []session.Message) (prompts [2]string, answer string, basis int) {
	count := 0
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
		line := strings.TrimSpace(text.String())
		if line == "" {
			continue
		}
		switch row.Role {
		case core.RoleAssistant:
			answer, basis = line, row.Sequence
		case core.RoleUser:
			if answer == "" {
				return prompts, "", 0
			}
			count++
			prompts[len(prompts)-count] = line
			if count == len(prompts) {
				return prompts, answer, basis
			}
		}
	}
	return prompts, "", 0
}
