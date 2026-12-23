package inspector

import (
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/muesli/reflow/wordwrap"
	"github.com/term-llm/term-llm/internal/inspect"
)

const keepaliveTitle = "Prompt Cache Keepalive"

// now is replaced by tests.
var now = time.Now

// renderCacheKeepalive returns the section and its number of lines. Its times
// are relative to the one in the title, since the overlay doesn't tick.
func (r *ContentRenderer) renderCacheKeepalive(rows []inspect.StatRow) (string, int) {
	if len(rows) == 0 {
		return "", 0
	}
	theme := r.styles.Theme()
	label := lipgloss.NewStyle().Foreground(theme.Muted)
	value := lipgloss.NewStyle().Foreground(theme.Text)
	at := now()
	lines := []string{lipgloss.NewStyle().Bold(true).Foreground(theme.Primary).Render(keepaliveTitle + " at " + at.Format(time.TimeOnly))}
	for _, row := range rows {
		text := row.Value
		if row.Time != nil {
			text = strings.TrimSpace(text + " " + relativeTime(*row.Time, at))
		}
		for i, line := range strings.Split(wordwrap.String(row.Label+": "+text, max(20, r.width-4)), "\n") {
			if rest, ok := strings.CutPrefix(line, row.Label+":"); i == 0 && ok {
				line = label.Render(row.Label+":") + value.Render(rest)
			} else {
				line = "  " + value.Render(line)
			}
			lines = append(lines, "  "+line)
		}
	}
	return strings.Join(lines, "\n") + "\n\n", len(lines) + 1
}

func relativeTime(t, at time.Time) string {
	clock := t.In(at.Location()).Format(time.TimeOnly)
	if t.In(at.Location()).YearDay() != at.YearDay() || at.Sub(t).Abs() > 24*time.Hour {
		clock = t.In(at.Location()).Format(time.DateTime)
	}
	switch d := t.Sub(at).Round(time.Second); {
	case d > 0:
		return clock + ", in " + d.String()
	case d == 0:
		return clock + ", now"
	default:
		return clock + ", " + (-d).String() + " ago"
	}
}

// ShowCacheKeepalive scrolls to the section.
func (m *Model) ShowCacheKeepalive() {
	for i, line := range m.contentLines {
		if strings.Contains(line, keepaliveTitle) {
			m.scrollY = i
			m.clampScroll()
			return
		}
	}
}
