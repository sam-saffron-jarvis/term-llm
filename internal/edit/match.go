// Package edit provides streaming edit parsing and application.
package edit

import (
	"fmt"
	"strings"

	"github.com/term-llm/term-llm/internal/textmatch"
)

// MatchLevel indicates which matching strategy succeeded.
type MatchLevel int

const (
	MatchExact         MatchLevel = iota // Direct string match
	MatchStripped                        // Whitespace-normalized match
	MatchBlankFiltered                   // Match with blank lines filtered out
	MatchNonContiguous                   // Match with ... elision markers
	MatchFuzzy                           // Levenshtein similarity match
)

func (m MatchLevel) String() string {
	switch m {
	case MatchExact:
		return "exact"
	case MatchStripped:
		return "stripped"
	case MatchBlankFiltered:
		return "blank-filtered"
	case MatchNonContiguous:
		return "non-contiguous"
	case MatchFuzzy:
		return "fuzzy"
	default:
		return "unknown"
	}
}

// MatchResult contains the result of a successful match.
type MatchResult struct {
	Level    MatchLevel // Which matching strategy succeeded
	Start    int        // Byte offset in content (inclusive)
	End      int        // Byte offset in content (exclusive)
	Original string     // The actual matched text from content
}

// elisionMarker is the token used for non-contiguous matching.
const elisionMarker = "..."

// similarityThreshold is the minimum similarity for fuzzy matching.
const similarityThreshold = 0.8

// FindMatch attempts to find the search string in content using multiple strategies.
// It tries in order: exact, stripped, non-contiguous (if ... present), fuzzy.
func FindMatch(content, search string) (MatchResult, error) {
	if search == "" {
		return MatchResult{}, fmt.Errorf("search string is empty")
	}

	// Level 1: Exact match
	if idx := strings.Index(content, search); idx >= 0 {
		return MatchResult{
			Level:    MatchExact,
			Start:    idx,
			End:      idx + len(search),
			Original: search,
		}, nil
	}

	// Level 2: Stripped (whitespace-normalized per line)
	if result, ok := findStrippedMatch(content, search); ok {
		return result, nil
	}

	// Level 3: Blank-filtered (ignore extra blank lines from LLM)
	if result, ok := findBlankFilteredMatch(content, search); ok {
		return result, nil
	}

	// Level 4: Non-contiguous (with ... markers)
	if strings.Contains(search, elisionMarker) {
		if result, ok := findNonContiguousMatch(content, search); ok {
			return result, nil
		}
	}

	// Level 5: Fuzzy (Levenshtein similarity)
	if result, ok := findFuzzyMatch(content, search); ok {
		return result, nil
	}

	return MatchResult{}, fmt.Errorf("search not found: %s", truncateForError(search, 80))
}

// FindMatchWithGuard searches only within a guarded line range.
// startLine and endLine are 1-indexed, inclusive.
func FindMatchWithGuard(content, search string, startLine, endLine int) (MatchResult, error) {
	if search == "" {
		return MatchResult{}, fmt.Errorf("search string is empty")
	}

	guardStart, guardEnd := lineRangeToByteRange(content, startLine, endLine)
	if guardStart >= guardEnd {
		return MatchResult{}, fmt.Errorf("not found within lines %d-%d: line range is empty", startLine, endLine)
	}
	guardedContent := content[guardStart:guardEnd]

	result, err := FindMatch(guardedContent, search)
	if err != nil {
		return MatchResult{}, fmt.Errorf("not found within lines %d-%d: %w", startLine, endLine, err)
	}

	// Adjust offsets back to full content
	result.Start += guardStart
	result.End += guardStart
	return result, nil
}

// ApplyMatch replaces the matched region with newString.
func ApplyMatch(content string, match MatchResult, newString string) string {
	return content[:match.Start] + newString + content[match.End:]
}

// findStrippedMatch tries to match with whitespace normalization.
func findStrippedMatch(content, search string) (MatchResult, bool) {
	contentLines := strings.Split(content, "\n")
	searchLines := strings.Split(search, "\n")

	if len(searchLines) == 0 {
		return MatchResult{}, false
	}

	// Trim search lines
	trimmedSearch := make([]string, len(searchLines))
	for i, line := range searchLines {
		trimmedSearch[i] = strings.TrimSpace(line)
	}

	// Try to find matching sequence
	for i := 0; i <= len(contentLines)-len(searchLines); i++ {
		match := true
		for j := 0; j < len(searchLines); j++ {
			if strings.TrimSpace(contentLines[i+j]) != trimmedSearch[j] {
				match = false
				break
			}
		}
		if match {
			// Calculate byte offsets
			start := 0
			for k := 0; k < i; k++ {
				start += len(contentLines[k]) + 1 // +1 for newline
			}
			end := start
			for k := 0; k < len(searchLines); k++ {
				end += len(contentLines[i+k])
				if k < len(searchLines)-1 {
					end++ // newline between matched lines
				}
			}
			// Handle trailing newline in search
			if strings.HasSuffix(search, "\n") && end < len(content) {
				end++
			}

			return MatchResult{
				Level:    MatchStripped,
				Start:    start,
				End:      end,
				Original: content[start:end],
			}, true
		}
	}

	return MatchResult{}, false
}

// findBlankFilteredMatch matches by filtering out empty/blank lines.
// This handles cases where LLMs add extra blank lines that don't exist in the file.
func findBlankFilteredMatch(content, search string) (MatchResult, bool) {
	contentLines := strings.Split(content, "\n")
	searchLines := strings.Split(search, "\n")

	// Filter out blank lines from search
	var nonBlankSearch []string
	for _, line := range searchLines {
		if strings.TrimSpace(line) != "" {
			nonBlankSearch = append(nonBlankSearch, strings.TrimSpace(line))
		}
	}

	if len(nonBlankSearch) == 0 {
		return MatchResult{}, false
	}

	// Find indices of non-blank lines in content
	type lineInfo struct {
		idx     int    // original index
		trimmed string // trimmed content
	}
	var nonBlankContent []lineInfo
	for i, line := range contentLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" {
			nonBlankContent = append(nonBlankContent, lineInfo{idx: i, trimmed: trimmed})
		}
	}

	if len(nonBlankContent) < len(nonBlankSearch) {
		return MatchResult{}, false
	}

	// Try to find matching sequence of non-blank lines
	for i := 0; i <= len(nonBlankContent)-len(nonBlankSearch); i++ {
		match := true
		for j := 0; j < len(nonBlankSearch); j++ {
			if nonBlankContent[i+j].trimmed != nonBlankSearch[j] {
				match = false
				break
			}
		}
		if match {
			// Found match - calculate byte range from first to last matched line
			firstLineIdx := nonBlankContent[i].idx
			lastLineIdx := nonBlankContent[i+len(nonBlankSearch)-1].idx

			start := 0
			for k := 0; k < firstLineIdx; k++ {
				start += len(contentLines[k]) + 1 // +1 for newline
			}
			end := start
			for k := firstLineIdx; k <= lastLineIdx; k++ {
				end += len(contentLines[k])
				if k < lastLineIdx {
					end++ // newline between matched lines
				}
			}
			// Include trailing newline if search had one
			if strings.HasSuffix(search, "\n") && end < len(content) {
				end++
			}

			return MatchResult{
				Level:    MatchBlankFiltered,
				Start:    start,
				End:      end,
				Original: content[start:end],
			}, true
		}
	}

	return MatchResult{}, false
}

// findNonContiguousMatch handles ... elision markers.
func findNonContiguousMatch(content, search string) (MatchResult, bool) {
	segments := strings.Split(search, elisionMarker)

	// Filter empty segments and trim
	var anchors []string
	for _, seg := range segments {
		trimmed := strings.TrimSpace(seg)
		if trimmed != "" {
			anchors = append(anchors, seg)
		}
	}

	if len(anchors) < 2 {
		return MatchResult{}, false
	}

	start := -1
	end := 0
	searchFrom := 0

	for i, anchor := range anchors {
		var relStart, relEnd int
		// Try exact match first
		if idx := strings.Index(content[searchFrom:], anchor); idx >= 0 {
			relStart = idx
			relEnd = idx + len(anchor)
		} else {
			// Try stripped match
			var ok bool
			relStart, relEnd, ok = findStrippedAnchor(content[searchFrom:], anchor)
			if !ok {
				return MatchResult{}, false
			}
		}

		absStart := searchFrom + relStart
		absEnd := searchFrom + relEnd
		if i == 0 {
			start = absStart
		}

		// Move past the matched span in content
		searchFrom = absEnd
		end = absEnd
	}

	return MatchResult{
		Level:    MatchNonContiguous,
		Start:    start,
		End:      end,
		Original: content[start:end],
	}, true
}

// findStrippedAnchor finds an anchor with whitespace tolerance and returns its
// actual [start, end) byte span in content.
func findStrippedAnchor(content, anchor string) (int, int, bool) {
	anchorLines := strings.Split(anchor, "\n")
	contentLines := strings.Split(content, "\n")

	if len(anchorLines) == 0 {
		return 0, 0, false
	}

	// Single line: find trimmed substring and preserve prefix/suffix text
	if len(anchorLines) == 1 {
		trimmedAnchor := strings.TrimSpace(anchor)
		hasLeadingSpace := len(anchor) > 0 && (anchor[0] == ' ' || anchor[0] == '\t')
		offset := 0
		for _, line := range contentLines {
			if pos := strings.Index(line, trimmedAnchor); pos >= 0 {
				start := offset + pos
				if hasLeadingSpace && strings.TrimSpace(line[:pos]) == "" {
					start = offset
				}
				return start, offset + pos + len(trimmedAnchor), true
			}
			offset += len(line) + 1
		}
		return 0, 0, false
	}

	// Multi-line: match sequence
	trimmedAnchor := make([]string, len(anchorLines))
	for i, line := range anchorLines {
		trimmedAnchor[i] = strings.TrimSpace(line)
	}

	offset := 0
	for i := 0; i <= len(contentLines)-len(anchorLines); i++ {
		match := true
		for j := 0; j < len(anchorLines); j++ {
			if strings.TrimSpace(contentLines[i+j]) != trimmedAnchor[j] {
				match = false
				break
			}
		}
		if match {
			end := offset
			for k := 0; k < len(anchorLines); k++ {
				end += len(contentLines[i+k])
				if k < len(anchorLines)-1 {
					end++ // newline between matched lines
				}
			}
			if end > offset && content[end-1] == '\r' && !strings.HasSuffix(anchor, "\r") {
				end--
			}
			return offset, end, true
		}
		offset += len(contentLines[i]) + 1
	}

	return 0, 0, false
}

// findFuzzyMatch uses Levenshtein distance for approximate matching.
func findFuzzyMatch(content, search string) (MatchResult, bool) {
	searchLines := strings.Split(search, "\n")
	contentLines := strings.Split(content, "\n")

	if len(searchLines) == 0 || len(contentLines) < len(searchLines) {
		return MatchResult{}, false
	}

	for i := 0; i <= len(contentLines)-len(searchLines); i++ {
		avgSim := 0.0
		allAboveThreshold := true

		for j := 0; j < len(searchLines); j++ {
			sim := lineSimilarity(contentLines[i+j], searchLines[j])
			if sim < similarityThreshold {
				allAboveThreshold = false
				break
			}
			avgSim += sim
		}

		if allAboveThreshold {
			avgSim /= float64(len(searchLines))
			if avgSim >= similarityThreshold {
				// Calculate byte offsets
				start := 0
				for k := 0; k < i; k++ {
					start += len(contentLines[k]) + 1
				}
				end := start
				for k := 0; k < len(searchLines); k++ {
					end += len(contentLines[i+k])
					if k < len(searchLines)-1 {
						end++ // newline between matched lines
					}
				}
				if strings.HasSuffix(search, "\n") && end < len(content) {
					end++
				}

				return MatchResult{
					Level:    MatchFuzzy,
					Start:    start,
					End:      end,
					Original: content[start:end],
				}, true
			}
		}
	}

	return MatchResult{}, false
}

// lineSimilarity computes similarity ratio between two strings (0.0 to 1.0).
func lineSimilarity(a, b string) float64 {
	return textmatch.LineSimilarity(a, b)
}

// lineRangeToByteRange converts 1-indexed line numbers to byte offsets.
func lineRangeToByteRange(content string, startLine, endLine int) (int, int) {
	if startLine < 0 || endLine < 0 || (startLine > 0 && endLine > 0 && startLine > endLine) {
		return len(content), len(content)
	}

	startOffset := 0
	if startLine > 1 {
		startOffset = len(content)
		lineCount := 0
		for i := 0; i < len(content); i++ {
			if content[i] == '\n' {
				lineCount++
				if lineCount == startLine-1 {
					startOffset = i + 1
					break
				}
			}
		}
	}

	endOffset := len(content)
	if endLine > 0 {
		lineCount := 0
		for i := 0; i < len(content); i++ {
			if content[i] == '\n' {
				lineCount++
				if lineCount == endLine {
					endOffset = i + 1
					break
				}
			}
		}
	}

	return startOffset, endOffset
}

// truncateForError truncates a string for error messages.
func truncateForError(s string, maxLen int) string {
	lines := strings.Split(s, "\n")
	if len(lines) > 3 {
		first := strings.TrimSpace(lines[0])
		last := strings.TrimSpace(lines[len(lines)-1])
		if last == "" && len(lines) > 1 {
			last = strings.TrimSpace(lines[len(lines)-2])
		}
		return fmt.Sprintf("%s ... %s", truncateString(first, 40), truncateString(last, 40))
	}

	result := strings.TrimSpace(s)
	return truncateString(result, maxLen)
}

func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
