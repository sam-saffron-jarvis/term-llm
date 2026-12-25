package tools

import "github.com/term-llm/term-llm/internal/greprerank"

// Ranked matches must not pass through formatGrepResultsWithBudget: it regroups
// by file and caps ten blocks/file, both of which would silently destroy rank order.
func formatRankedGrepResultsWithBudget(matches []GrepMatch, note func(displayed int) string, budget int) string {
	items := make([]greprerank.Item, len(matches))
	for i, m := range matches {
		items[i] = greprerank.Item{Path: m.FilePath, Block: m.Context}
	}
	return greprerank.FormatRanked(items, note, budget)
}
