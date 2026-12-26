package chat

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/tui/inspector"
	"github.com/term-llm/term-llm/internal/ui"
)

func newImageStream(t *testing.T) *Model {
	t.Helper()
	t.Setenv("TERM_LLM_IMAGE_PROTOCOL", "kitty")
	m := newTestChatModel(true)
	m.width, m.height = 60, 20
	m.dialog.SetSize(m.width, m.height)
	m.syncAltScreenViewportHeight(m.buildFooterLayout().height)
	m.streamRenderMinInterval = 0
	m.streaming = true
	m.tracker = ui.NewToolTracker()
	return m
}

// Deliver acknowledgements through Update, including when a child owns input.
func checkImageFrame(t *testing.T, m *Model, uploads, placements, removals int) {
	t.Helper()
	v := m.View()
	if strings.Contains(v.Content, viewportImageMarkerPrefix) || strings.Contains(v.Content, "\x1b_G") {
		t.Fatalf("image controls in viewport: %q", v.Content)
	}
	for command, want := range map[string]int{"a=t,": uploads, "a=p,": placements, "a=d,d=i,": removals} {
		if got := strings.Count(v.PostFrame, command); got != want {
			t.Fatalf("%s count = %d, want %d in %q", command, got, want, v.PostFrame)
		}
	}
	if v.PostFrame != "" {
		if v.PostFrameMsg == nil {
			t.Fatal("missing image acknowledgement callback")
		}
		m.Update(v.PostFrameMsg(nil))
	}
}

func TestKittyStreamingImagesScrollAwayAndBack(t *testing.T) {
	m := newImageStream(t)
	for range 2 {
		m.tracker.AddImageSegment(writeChatTestPNG(t))
		checkImageFrame(t, m, 1, 1, 0)
	}
	m.tracker.AddTextSegment("Trailing text", m.width)
	checkImageFrame(t, m, 0, 0, 0)
	m.tracker.AddTextSegment(strings.Repeat("\n\nAnother paragraph.", 20), m.width)
	checkImageFrame(t, m, 0, 0, 2)
	m.viewport.GotoTop()
	checkImageFrame(t, m, 0, 2, 0)
	m.tracker.HandleToolStart("wave", "read_file", "(example.go)", nil)
	checkImageFrame(t, m, 0, 0, 0)
	last := m.viewCache.lastSetContentAt
	m.Update(ui.WaveTickMsg{})
	checkImageFrame(t, m, 0, 0, 0)
	if m.viewCache.lastSetContentAt != last || strings.Contains(strings.Join(m.contentLines, "\n"), viewportImageMarkerPrefix) {
		t.Fatal("animation tick rebuilt the viewport or cached raw markers")
	}
}

func TestKittyCachedViewportBehindPanels(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, hidden int
		open, close   func(*Model)
	}{
		{"dialog", 160, 1, func(m *Model) { m.dialog.ShowContent("Help", strings.Repeat("modal line\n", 14)) }, func(m *Model) { m.dialog.Close() }},
		{"left of dialog", 10, 0, func(m *Model) { m.dialog.ShowContent("Help", strings.Repeat("modal line\n", 14)) }, func(m *Model) { m.dialog.Close() }},
		{"side question", 160, 1, func(m *Model) { m.sideQuestion.Visible = true }, func(m *Model) { m.sideQuestion.Visible = false }},
		{"inspector", 160, 1, func(m *Model) {
			m.inspectorModel = inspector.NewWithConfig(nil, m.width, m.height, m.styles, nil, nil)
			m.inspectorMode = true
		}, func(m *Model) { m.Update(inspector.CloseMsg{}) }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newImageStream(t)
			m.tracker.AddPreRenderedTextSegment(strings.Repeat("context line\n", 5))
			m.tracker.AddImageSegment(writeChatTestPNGSize(t, tt.width, 80))
			checkImageFrame(t, m, 1, 1, 0)
			tt.open(m)
			checkImageFrame(t, m, 0, 0, tt.hidden)
			checkImageFrame(t, m, 0, 0, 0)
			tt.close(m)
			checkImageFrame(t, m, 0, tt.hidden, 0)
			checkImageFrame(t, m, 0, 0, 0)
		})
	}
}
