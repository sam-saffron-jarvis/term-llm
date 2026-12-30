package skills

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/bubbles/v2/spinner"
	"charm.land/bubbles/v2/textinput"
	"github.com/charmbracelet/x/ansi"
	"github.com/term-llm/term-llm/internal/skills"
	"github.com/term-llm/term-llm/internal/ui"
)

func TestViewBrowse_EmptyAndSearchStatus(t *testing.T) {
	for _, tt := range []struct {
		name                            string
		installed, loading, pending, ai bool
		query                           string
		err                             error
		wantTitle, wantIndicator        string
		wantStatus, wantEmptyResults    string
	}{
		{
			name: "no installed skills", installed: true,
			wantTitle: "Installed Skills (type to search marketplace)", wantIndicator: "[AI: off]",
			wantEmptyResults: "No skills installed yet. Type to search the marketplace.\n",
		},
		{
			name: "debouncing still shows no matches", pending: true, ai: true, query: "demo",
			wantTitle: "Skills Browser (SkillsMP.com)", wantIndicator: "[AI]", wantStatus: " ...",
			wantEmptyResults: "No skills match 'demo'. Try a different search.\n",
		},
		{
			name: "loading AI takes precedence over debounce", loading: true, pending: true, ai: true, query: "demo",
			wantTitle: "Skills Browser (SkillsMP.com)", wantIndicator: "[AI]", wantStatus: " AI searching...",
		},
		{
			name: "loading keyword search", loading: true, query: "demo",
			wantTitle: "Skills Browser (SkillsMP.com)", wantIndicator: "[AI: off]", wantStatus: " Searching...",
		},
		{
			name: "error suppresses no matches", query: "demo", err: errors.New("search failed"),
			wantTitle: "Skills Browser (SkillsMP.com)", wantIndicator: "[AI: off]",
			wantEmptyResults: "Error: search failed\n",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := Model{
				input: textinput.New(), spinner: spinner.New(),
				showingInstalled: tt.installed, loading: tt.loading, searching: tt.pending,
				useAISearch: tt.ai, filterText: tt.query, err: tt.err,
			}
			m.input.Focus()
			status := tt.wantStatus
			if status != "" {
				status = ui.StripANSI(m.spinner.View()) + status
			}
			want := tt.wantTitle + "\n\n" + ui.StripANSI(m.input.View()) + " " + tt.wantIndicator + "\n" +
				status + "\n" + tt.wantEmptyResults + "\n" +
				"Type to search • [↑↓] select • [Ctrl+A] toggle AI • [Esc] quit\n"
			if got := ui.StripANSI(m.viewBrowse()); got != want {
				t.Errorf("browse view = %q, want %q", got, want)
			}
		})
	}
}

func TestViewBrowse_VisibleRows(t *testing.T) {
	m := Model{
		width: 24, height: 20, input: textinput.New(), cursor: 2,
		err: errors.New("offline"), message: "Using cached results",
		filteredList: []skills.RemoteSkill{
			{Name: "first"},
			{Name: "second", Category: "utilities"},
			{Name: "third", Author: "alice", Category: "testing", Stars: 42, Description: "abcdefghijklmnopqrstuvwxyz"},
			{Name: "fourth"},
		},
		installed: map[string][]string{"second": {"a"}, "third": {"b", "c"}},
	}
	const rangeLabel = "  Showing 2-3 of 4 skills"
	rows := "Error: offline\nUsing cached results\n" +
		"  second [installed]\n    utilities\n    (no description)\n" +
		"> third [installed 2] ★42\n    by alice | testing\n    abcdefghijklmno...\n" +
		strings.Repeat(" ", len(rangeLabel)) + "\n" + rangeLabel + "\n\n" // Lip Gloss pads the range label's first line.
	unfocusedHelp := "[Enter/i] install  [s] show  [d] delete  [g] GitHub  [Ctrl+A] AI  [Tab] filter  [q] quit\n"
	focusedHelp := "Type to search • [↑↓] select • [Ctrl+A] toggle AI • [Esc] quit\n"
	if got, want := ui.StripANSI(m.viewBrowse()), rows+unfocusedHelp; !strings.HasSuffix(got, want) {
		t.Errorf("unfocused browse view = %q, want suffix %q", got, want)
	}
	m.input.Focus()
	if got, want := ui.StripANSI(m.viewBrowse()), strings.Replace(rows, "> third", "  third", 1)+focusedHelp; !strings.HasSuffix(got, want) {
		t.Errorf("focused browse view = %q, want suffix %q", got, want)
	}
}

func TestWriteBrowseSkill_DescriptionTruncationWidthAndUTF8Safe(t *testing.T) {
	ascii := strings.Repeat("a", 200)
	tests := []struct {
		name  string
		desc  string
		width int
	}{
		{"width zero", ascii, 0},
		{"width 8", ascii, 8},
		{"width 9", ascii, 9},
		{"multibyte at 80", strings.Repeat("a", 70) + strings.Repeat("é", 40), 80},
		{"wide CJK at 24", strings.Repeat("日", 30), 24},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var b strings.Builder
			m := Model{width: tt.width}
			m.writeBrowseSkill(&b, skills.RemoteSkill{Name: "demo", Description: tt.desc}, false)
			got := b.String()
			if !utf8.ValidString(got) || strings.ContainsRune(got, utf8.RuneError) {
				t.Fatalf("writeBrowseSkill produced invalid UTF-8: %q", got)
			}
			lines := strings.Split(strings.TrimSuffix(ansi.Strip(got), "\n"), "\n")
			descLine := lines[len(lines)-1]
			if tt.width >= 6 {
				if w := ansi.StringWidth(descLine); w > tt.width {
					t.Fatalf("description line width = %d, want <= %d (%q)", w, tt.width, descLine)
				}
			}
		})
	}
}
