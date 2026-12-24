package memory

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	// Bounds on the lookups that date one mined fragment.
	maxRecentFragmentLinks = 8
	recentSpanTailMessages = 50
)

// recentEvidence is the numbered text shown to the model, with the time code
// holds for each number. Every text field must already be sanitized.
type recentEvidence struct {
	strings.Builder
	sources []recentSource
}

func (s recentSource) label(number int) string {
	if s.Unresolved || s.At.IsZero() {
		return fmt.Sprintf("[%d date unknown, add only]", number)
	}
	return fmt.Sprintf("[%d %s]", number, s.At.UTC().Format(time.RFC3339))
}

// indentEvidence keeps a body from starting a line that looks like a new entry.
func indentEvidence(text string) string {
	return strings.ReplaceAll(strings.TrimSpace(text), "\n", "\n  ")
}

func (e *recentEvidence) add(source recentSource, title, body string) {
	if e.Len() > 0 {
		e.WriteString("\n\n")
	}
	e.sources = append(e.sources, source)
	fmt.Fprintf(e, "%s %s:\n  %s", source.label(len(e.sources)), title, indentEvidence(body))
}

// addFragments appends fragments, skipping any that would pass maxChars.
func (e *recentEvidence) addFragments(ctx context.Context, store *memorydb.Store, sessions session.Store, fragments []memorydb.Fragment, maxChars int, protection *memoryProtection) error {
	used := 0
	for _, frag := range fragments {
		title, body := "Fragment "+protection.sanitize(frag.Path), protection.sanitize(frag.Content)
		if used+len(title)+len(body) > maxChars {
			continue
		}
		source, err := recentFragmentSource(ctx, store, sessions, frag)
		if err != nil {
			return err
		}
		used += len(title) + len(body)
		e.add(source, title, body)
	}
	return nil
}

// recentFragmentSource dates a fragment's current text by when its fact was
// said, not when it was mined. Links written at or after the last edit describe
// that text; older links alone mean someone has edited it by hand since.
func recentFragmentSource(ctx context.Context, store *memorydb.Store, sessions session.Store, frag memorydb.Fragment) (recentSource, error) {
	source := recentSource{At: frag.UpdatedAt}
	links, err := store.GetFragmentSources(ctx, frag.Agent, frag.Path)
	if err != nil {
		return source, fmt.Errorf("date fragment for recent.md: %w", err)
	}
	// Link rows have second precision and are written just after the edit.
	edited := frag.UpdatedAt.Truncate(time.Second)
	current := slices.DeleteFunc(slices.Clone(links), func(link memorydb.FragmentSource) bool { return link.CreatedAt.Before(edited) })
	if len(current) == 0 {
		source.Unresolved = len(links) == 0 && frag.Source == memorydb.DefaultSourceMine
		return source, nil
	}
	var newest time.Time
	for _, link := range current[max(0, len(current)-maxRecentFragmentLinks):] {
		if at := lastMessageTime(ctx, sessions, link); at.After(newest) {
			newest = at
		}
	}
	if newest.IsZero() {
		source.Unresolved = true
		return source, ctx.Err()
	}
	source.At = newest
	return source, nil
}

// lastMessageTime returns the newest time in the span's tail, since sequence and
// time order can differ. It is zero when the session or span is unreadable.
func lastMessageTime(ctx context.Context, sessions session.Store, link memorydb.FragmentSource) (at time.Time) {
	if sessions == nil {
		return at
	}
	messages, err := sessions.GetMessagesFrom(ctx, link.SessionID, max(link.TurnStart, link.TurnEnd-recentSpanTailMessages), recentSpanTailMessages)
	if err != nil {
		return at
	}
	for _, msg := range messages {
		if msg.Sequence < link.TurnEnd && msg.CreatedAt.After(at) {
			at = msg.CreatedAt
		}
	}
	return at
}

// listRecentFragments returns the fragments automated memory may read, most
// recently edited first.
func listRecentFragments(ctx context.Context, store *memorydb.Store, agent string, protection *memoryProtection) ([]memorydb.Fragment, error) {
	fragments, err := store.ListFragments(ctx, memorydb.ListOptions{Agent: agent})
	if err != nil {
		return nil, fmt.Errorf("list fragments for recent.md: %w", err)
	}
	fragments = protection.included(fragments)
	slices.SortStableFunc(fragments, func(a, b memorydb.Fragment) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return fragments, nil
}
