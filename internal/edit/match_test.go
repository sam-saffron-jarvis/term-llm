package edit

import (
	"context"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestFindMatch_Exact(t *testing.T) {
	content := `func main() {
	fmt.Println("hello")
}
`
	search := `fmt.Println("hello")`

	result, err := FindMatch(content, search)
	must.NoErr(t, err)

	if result.Level != MatchExact {
		t.Errorf("expected MatchExact, got %v", result.Level)
	}

	if result.Original != search {
		t.Errorf("expected original %q, got %q", search, result.Original)
	}
}

func TestFindMatch_Stripped(t *testing.T) {
	content := `func main() {
	fmt.Println("hello")
}
`
	// Search with different indentation
	search := `func main() {
fmt.Println("hello")
}`

	result, err := FindMatch(content, search)
	must.NoErr(t, err)

	if result.Level != MatchStripped {
		t.Errorf("expected MatchStripped, got %v", result.Level)
	}
}

func TestFindMatch_NonContiguous(t *testing.T) {
	content := `func main() {
	x := 1
	y := 2
	z := 3
	fmt.Println(x, y, z)
}
`
	// Search with ... to skip middle lines
	search := `func main() {
...
	fmt.Println(x, y, z)
}`

	result, err := FindMatch(content, search)
	must.NoErr(t, err)

	if result.Level != MatchNonContiguous {
		t.Errorf("expected MatchNonContiguous, got %v", result.Level)
	}

	// Verify the match spans from func main() to closing brace
	expected := `func main() {
	x := 1
	y := 2
	z := 3
	fmt.Println(x, y, z)
}`
	if result.Original != expected {
		t.Errorf("expected original:\n%s\ngot:\n%s", expected, result.Original)
	}
}

func TestFindMatch_Fuzzy(t *testing.T) {
	content := `func main() {
	fmt.Println("hello world")
}
`
	// Search with small typo (Prinltn instead of Println)
	search := `func main() {
	fmt.Prinltn("hello world")
}`

	result, err := FindMatch(content, search)
	must.NoErr(t, err)

	if result.Level != MatchFuzzy {
		t.Errorf("expected MatchFuzzy, got %v", result.Level)
	}
}

func TestFindMatch_NotFound(t *testing.T) {
	content := `func main() {
	fmt.Println("hello")
}
`
	search := `func nonexistent() {
	completely different code
}`

	_, err := FindMatch(content, search)
	if err == nil {
		t.Error("expected error for non-matching search")
	}
}

func TestFindMatchWithGuard(t *testing.T) {
	content := `line 1
line 2
target line
line 4
line 5
`
	search := "target line"

	// Guard includes target line (line 3)
	result, err := FindMatchWithGuard(content, search, 2, 4)
	must.NoErr(t, err)

	if result.Level != MatchExact {
		t.Errorf("expected MatchExact, got %v", result.Level)
	}

	// Guard excludes target line
	_, err = FindMatchWithGuard(content, search, 4, 5)
	if err == nil {
		t.Error("expected error when search is outside guard range")
	}

	// Open-ended and beyond-EOF end guards remain valid
	for _, tc := range []struct {
		name       string
		start, end int
		wantMatch  bool
	}{
		{"open start", 0, 3, true},
		{"open end", 3, 0, true},
		{"end past EOF", 2, 100, true},
		{"reversed range", 4, 2, false},
		{"negative start", -1, 3, false},
		{"negative end", 1, -2, false},
		{"start past EOF", 100, 200, false},
		{"open end start past EOF", 100, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := FindMatchWithGuard(content, search, tc.start, tc.end)
			if tc.wantMatch != (err == nil) {
				t.Fatalf("FindMatchWithGuard(%d, %d) err = %v, wantMatch %v", tc.start, tc.end, err, tc.wantMatch)
			}
		})
	}
}

func TestStreamEditExecutor_InvalidGuardFailsClosed(t *testing.T) {
	const content = "one\ntwo\nthree\nfour\n"
	const resp = "[FILE: a.txt]\n<<<<<<< SEARCH\ntwo\n=======\nTWO\n>>>>>>> REPLACE\n[/FILE]\n"
	for _, tc := range []struct {
		name      string
		guard     [2]int
		wantEdits int
	}{
		{"ordered", [2]int{2, 4}, 1},
		{"reversed", [2]int{4, 2}, 0},
		{"past EOF", [2]int{100, 200}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := mockprovider.NewMockProvider("mock")
			for range MaxRetryAttempts {
				provider.AddTextResponse(resp)
			}
			exec := NewStreamEditExecutor(provider, "mock", ExecutorConfig{
				FileContents: map[string]string{"a.txt": content},
				Guards:       map[string][2]int{"a.txt": tc.guard},
			})
			results, _, err := exec.Execute(context.Background(), nil)
			if len(results) != tc.wantEdits {
				t.Fatalf("got %d edits (err=%v), want %d", len(results), err, tc.wantEdits)
			}
		})
	}
}

func TestApplyMatch_NonContiguousWhitespaceSpan(t *testing.T) {
	const replacement = "\tcall(3)"
	tests := []struct {
		name, content, search, want string
	}{
		{
			name:    "spaces for tab preserves following line",
			content: "\topen(1,\n\t\t2)\n\tclose()\nkeep()\n",
			search:  "\topen(...    close()",
			want:    "\tcall(3)\nkeep()\n",
		},
		{
			name:    "tab for spaces leaves no trailing fragment",
			content: "    open(1,\n        2)\n    close()\nkeep()\n",
			search:  "    open(...\tclose()",
			want:    "\tcall(3)\nkeep()\n",
		},
		{
			name:    "spaces for tab at EOF",
			content: "\topen(1,\n\t\t2)\n\tclose()",
			search:  "\topen(...    close()",
			want:    "\tcall(3)",
		},
		{
			name:    "mismatched first anchor includes actual indentation",
			content: "\topen(1,\n\t\t2)\n\tclose()\nkeep()\n",
			search:  "    open(...    close()",
			want:    "\tcall(3)\nkeep()\n",
		},
		{
			name:    "single-line anchor preserves inline prefix and suffix",
			content: "pre(); open(1,\n\t2)\n\tclose() // note\nkeep()\n",
			search:  "  open(...    close()",
			want:    "pre(); \tcall(3) // note\nkeep()\n",
		},
		{
			name:    "multiline anchors use actual file bytes and preserve CRLF",
			content: "\topen(1,\r\n\t\t2)\r\n\tmid()\r\n\tclose(\r\n\t\t3)\r\nkeep()\r\n",
			search:  "    open(1,\n        2)...    close(\n        3)",
			want:    "\tcall(3)\r\nkeep()\r\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			match, err := FindMatch(tt.content, tt.search)
			must.NoErr(t, err)
			if match.Level != MatchNonContiguous {
				t.Fatalf("level = %v, want %v", match.Level, MatchNonContiguous)
			}
			if got := ApplyMatch(tt.content, match, replacement); got != tt.want {
				t.Fatalf("ApplyMatch = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestApplyMatch(t *testing.T) {
	content := "hello world"
	search := "world"

	result, err := FindMatch(content, search)
	must.NoErr(t, err)

	newContent := ApplyMatch(content, result, "universe")
	expected := "hello universe"

	if newContent != expected {
		t.Errorf("expected %q, got %q", expected, newContent)
	}
}

func TestLineRangeToByteRange(t *testing.T) {
	content := "line1\nline2\nline3\nline4\nline5"

	tests := []struct {
		name      string
		startLine int
		endLine   int
		wantStart int
		wantEnd   int
	}{
		{"full file", 1, 5, 0, len(content)},
		{"lines 2-3", 2, 3, 6, 18}, // "line2\nline3\n" starts at 6
		{"from line 3", 3, 0, 12, len(content)},
		{"to line 2", 0, 2, 0, 12},
		{"end past EOF", 2, 100, 6, len(content)},
		{"reversed range", 4, 2, len(content), len(content)},
		{"start past EOF", 100, 200, len(content), len(content)},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start, end := lineRangeToByteRange(content, tt.startLine, tt.endLine)
			if start != tt.wantStart {
				t.Errorf("start: got %d, want %d", start, tt.wantStart)
			}
			if end != tt.wantEnd {
				t.Errorf("end: got %d, want %d", end, tt.wantEnd)
			}
		})
	}
}

// Regression tests for the trailing-newline offset bug:
// When a match is not at the end of the file, the end byte offset must NOT
// include the newline after the last matched line. If it did, ApplyMatch would
// concatenate the replacement's last line with the following line (no separator).

func TestApplyMatch_Stripped_MidFile(t *testing.T) {
	// The matched block is in the middle of the file (line C follows it).
	content := "line A\n\tline B\nline C\n"
	// Stripped match: different indentation on line B
	search := "line A\nline B"

	result, err := FindMatch(content, search)
	must.NoErr(t, err)
	if result.Level != MatchStripped {
		t.Errorf("expected MatchStripped, got %v", result.Level)
	}

	got := ApplyMatch(content, result, "new A\nnew B")
	want := "new A\nnew B\nline C\n"
	if got != want {
		t.Errorf("ApplyMatch result:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestApplyMatch_Fuzzy_MidFile(t *testing.T) {
	// The matched block is in the middle of the file (line C follows it).
	content := "line A\n\tfmt.Println(\"hello world\")\nline C\n"
	// Fuzzy match: small typo in the search
	search := "line A\n\tfmt.Prinltn(\"hello world\")"

	result, err := FindMatch(content, search)
	must.NoErr(t, err)
	if result.Level != MatchFuzzy {
		t.Errorf("expected MatchFuzzy, got %v", result.Level)
	}

	got := ApplyMatch(content, result, "new A\nnew B")
	want := "new A\nnew B\nline C\n"
	if got != want {
		t.Errorf("ApplyMatch result:\ngot:  %q\nwant: %q", got, want)
	}
}

func TestLineSimilarity(t *testing.T) {
	tests := []struct {
		a, b   string
		minSim float64
		maxSim float64
	}{
		{"hello", "hello", 1.0, 1.0},
		{"hello", "helo", 0.7, 0.9},
		{"hello", "world", 0.0, 0.3},
		{"  hello  ", "hello", 1.0, 1.0}, // whitespace trimmed
	}

	for _, tt := range tests {
		sim := lineSimilarity(tt.a, tt.b)
		if sim < tt.minSim || sim > tt.maxSim {
			t.Errorf("lineSimilarity(%q, %q) = %f, want between %f and %f",
				tt.a, tt.b, sim, tt.minSim, tt.maxSim)
		}
	}
}
