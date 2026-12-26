package chat

import (
	"os"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/term-llm/term-llm/internal/termimage"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/ui"
)

func halfblockGrid(s string) (first, rows, cols int, colored bool) {
	first, colored = -1, true
	for i, line := range strings.Split(s, "\n") {
		if c := strings.Count(line, "▀"); c > 0 {
			if first < 0 {
				first = i
			}
			rows++
			cols = max(cols, c)
			colored = colored && strings.Contains(line, "\x1b[38;2;") && strings.Contains(line, "\x1b[48;2;")
		}
	}
	return first, rows, cols, rows > 0 && colored
}

func checkCleanANSIView(t *testing.T, v tea.View) {
	t.Helper()
	if v.PostFrame != "" || strings.Contains(v.Content, viewportImageMarkerPrefix) || strings.Contains(v.Content, "\x1b_G") || strings.Contains(v.Content, "\U0010eeee") {
		t.Fatalf("leaked marker or graphic controls: postFrame=%q content=%q", v.PostFrame, v.Content)
	}
}

func selectViewport(m *Model) string {
	m.Update(tea.MouseClickMsg{X: 0, Y: 0, Button: tea.MouseLeft})
	m.Update(tea.MouseMotionMsg{X: m.width - 1, Y: m.viewport.Height() - 1, Button: tea.MouseLeft})
	m.Update(tea.MouseReleaseMsg{X: m.width - 1, Y: m.viewport.Height() - 1, Button: tea.MouseLeft})
	return m.extractSelectedText()
}

func TestANSIViewportDefersDecodeSelectionAndResize(t *testing.T) {
	t.Setenv("TERM_LLM_IMAGE_PROTOCOL", "ansi")
	termimage.ClearCache()
	path := writeChatTestPNGSize(t, 600, 300)
	fullPNG, err := os.ReadFile(path)
	must.NoErr(t, err, "read synthetic PNG")
	// Keep only PNG signature + IHDR so offscreen layout cannot decode pixels.
	must.NoErr(t, os.Truncate(path, 33), "truncate PNG to header")
	m := newTestChatModel(true)
	m.width, m.height = 80, 26
	m.streamRenderMinInterval = 0
	m.streaming = true
	m.tracker = ui.NewToolTracker()
	m.syncAltScreenViewportHeight(m.buildFooterLayout().height)
	m.tracker.AddImageSegment(path)
	m.tracker.AddPreRenderedTextSegment(strings.Repeat("tail line\n", 40))
	m.bumpContentVersion()
	off := m.View()
	checkCleanANSIView(t, off)
	if _, rows, _, _ := halfblockGrid(off.Content); rows != 0 {
		t.Fatalf("offscreen ANSI image painted %d halfblock rows", rows)
	}
	laidOutLines := m.viewport.TotalLineCount()
	// A readable header can still lead to a failed decode. Don't paint the
	// plain half-blocks used for selection or drop the caption.
	m.viewport.GotoTop()
	failed := m.View()
	checkCleanANSIView(t, failed)
	if strings.Contains(failed.Content, "▀") || !strings.Contains(ansi.Strip(failed.Content), "[Generated image:") {
		t.Fatal("bad preview leaked its backing grid or lost its caption")
	}
	m.viewport.GotoBottom()
	_ = m.View()
	must.NoErr(t, os.WriteFile(path, fullPNG, 0o600), "restore PNG pixels")
	m.viewport.GotoTop()
	vis := m.View()
	checkCleanANSIView(t, vis)
	firstRow, visRows, visCols, visColored := halfblockGrid(vis.Content)
	if !visColored || !strings.Contains(ansi.Strip(vis.Content), "[Generated image:") || visRows < 4 || visCols < 10 || laidOutLines < 40+visRows {
		t.Fatalf("visible ANSI mismatch: laidOut=%d grid=%dx%d colored=%v", laidOutLines, visCols, visRows, visColored)
	}
	m.viewport.SetYOffset(firstRow + 2)
	part := m.View()
	checkCleanANSIView(t, part)
	if _, r, c, colored := halfblockGrid(part.Content); !colored || r != visRows-2 || c != visCols {
		t.Fatalf("partial scroll grid=%dx%d colored=%v, want %dx%d", c, r, colored, visCols, visRows-2)
	}
	m.viewport.GotoTop()
	_ = m.View()
	copied, selView := selectViewport(m), m.View()
	checkCleanANSIView(t, selView)
	_, sr, sc, sColored := halfblockGrid(selView.Content)
	_, cr, cc, cColored := halfblockGrid(copied)
	if !sColored || sr != visRows || sc != visCols || cColored || cr != visRows || cc != visCols || !strings.Contains(copied, "[Generated image: "+path+"]") || strings.Contains(copied, "\x1b") || strings.Contains(copied, viewportImageMarkerPrefix) {
		t.Fatalf("selection mismatch: view=%dx%d(%v) copied=%dx%d(%v) text=%q", sc, sr, sColored, cc, cr, cColored, copied)
	}
	m.applyWindowSize(tea.WindowSizeMsg{Width: 30, Height: 22})
	m.viewport.GotoTop()
	resized := m.View()
	checkCleanANSIView(t, resized)
	_, resRows, resCols, resColored := halfblockGrid(resized.Content)
	_, cResRows, cResCols, cResColored := halfblockGrid(selectViewport(m))
	if !resColored || !strings.Contains(ansi.Strip(resized.Content), "[Generated image:") || resRows == 0 || resRows >= visRows || resCols == 0 || resCols >= visCols || resCols > 28 || cResColored || cResRows != resRows || cResCols != resCols {
		t.Fatalf("resized=%dx%d(%v) copied=%dx%d(%v), want smaller than %dx%d and <=28 cols", resCols, resRows, resColored, cResCols, cResRows, cResColored, visCols, visRows)
	}
}
