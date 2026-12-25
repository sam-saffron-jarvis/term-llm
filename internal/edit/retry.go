package edit

import (
	"fmt"
	"strings"
)

// RetryContext contains context for building a retry prompt after a failed edit.
type RetryContext struct {
	FilePath      string   // Path to the file that failed
	FailedSearch  string   // The search string that didn't match (search/replace)
	DiffLines     []string // The diff lines that failed (unified diff)
	FileContent   string   // Current content of the file
	Reason        string   // Why the edit failed
	PartialOutput string   // What the LLM output before failure
	AttemptNumber int      // Which retry attempt this is (0 = first try)
}

// RetryDiagnostic contains full context for diagnostic logging when a retry occurs.
type RetryDiagnostic struct {
	AttemptNumber int           // Which retry attempt (1-indexed)
	RetryContext  *RetryContext // The context that triggered the retry
	SystemPrompt  string        // The system prompt sent to the LLM
	UserPrompt    string        // The user prompt sent to the LLM
	Provider      string        // Provider name (e.g., "Anthropic (claude-sonnet-4-5)")
	Model         string        // Model name
}

// BuildRetryPrompt creates a prompt to help the LLM retry after a failed edit.
func BuildRetryPrompt(ctx RetryContext) string {
	var sb strings.Builder

	sb.WriteString("Edit failed. Please retry with corrected content.\n\n")

	sb.WriteString(fmt.Sprintf("**File:** %s\n\n", ctx.FilePath))
	sb.WriteString(fmt.Sprintf("**Error:** %s\n\n", ctx.Reason))

	if ctx.FailedSearch != "" {
		sb.WriteString("**Your search block:**\n```\n")
		sb.WriteString(ctx.FailedSearch)
		if !strings.HasSuffix(ctx.FailedSearch, "\n") {
			sb.WriteString("\n")
		}
		sb.WriteString("```\n\n")
	}

	if len(ctx.DiffLines) > 0 {
		sb.WriteString("**Your diff:**\n```\n")
		for _, line := range ctx.DiffLines {
			sb.WriteString(line)
			sb.WriteString("\n")
		}
		sb.WriteString("```\n\n")
	}

	// Show relevant portion of the file
	if ctx.FileContent != "" {
		nearby := findNearbyContent(ctx.FileContent, ctx.FailedSearch, 15)
		if nearby != "" {
			sb.WriteString("**Relevant file content:**\n```\n")
			sb.WriteString(nearby)
			if !strings.HasSuffix(nearby, "\n") {
				sb.WriteString("\n")
			}
			sb.WriteString("```\n\n")
		}
	}

	sb.WriteString("Please provide the edit again with the EXACT text from the file.\n")
	sb.WriteString("Copy the text character-for-character, including whitespace and indentation.\n")

	return sb.String()
}

// findNearbyContent finds the portion of the file most relevant to the failed search.
func findNearbyContent(content, search string, contextLines int) string {
	if search == "" {
		// No search, return first portion of file
		return extractLines(content, 1, contextLines*2)
	}

	lines := strings.Split(content, "\n")
	searchLines := strings.Split(search, "\n")

	if len(searchLines) == 0 {
		return extractLines(content, 1, contextLines*2)
	}

	// Find best matching line
	firstSearchLine := strings.TrimSpace(searchLines[0])
	bestMatchIdx := -1
	bestMatchScore := 0.0

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}

		// Exact substring match
		if strings.Contains(trimmed, firstSearchLine) || strings.Contains(firstSearchLine, trimmed) {
			bestMatchIdx = i
			bestMatchScore = 1.0
			break
		}

		// Similarity match
		sim := lineSimilarity(trimmed, firstSearchLine)
		if sim > bestMatchScore && sim > 0.5 {
			bestMatchScore = sim
			bestMatchIdx = i
		}
	}

	if bestMatchIdx < 0 {
		// No good match found, return first portion
		return extractLines(content, 1, contextLines*2)
	}

	// Extract lines around the best match
	startLine := bestMatchIdx - contextLines
	if startLine < 0 {
		startLine = 0
	}
	endLine := bestMatchIdx + contextLines
	if endLine > len(lines) {
		endLine = len(lines)
	}

	return extractLinesWithNumbers(lines, startLine, endLine)
}

// extractLines extracts lines startLine to endLine (1-indexed) from content.
func extractLines(content string, startLine, endLine int) string {
	lines := strings.Split(content, "\n")
	return extractLinesWithNumbers(lines, startLine-1, endLine)
}

// extractLinesWithNumbers extracts lines with line numbers (0-indexed input).
func extractLinesWithNumbers(lines []string, start, end int) string {
	if start < 0 {
		start = 0
	}
	if end > len(lines) {
		end = len(lines)
	}
	if start >= end {
		return ""
	}

	var sb strings.Builder
	for i := start; i < end; i++ {
		sb.WriteString(fmt.Sprintf("%4d: %s\n", i+1, lines[i]))
	}
	return strings.TrimSuffix(sb.String(), "\n")
}
