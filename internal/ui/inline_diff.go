package ui

import (
	"fmt"
	"os"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"golang.org/x/term"
)

// Background colors for diff lines (RGB values for true color)
// These are very subtle tints - almost black with a slight color hint
var (
	diffAddBg    = [3]int{30, 60, 30} // dark green tint
	diffRemoveBg = [3]int{60, 30, 30} // dark red tint

	// Stronger backgrounds for word-level changes within a line
	diffAddBgStrong    = [3]int{40, 90, 40} // brighter green for changed words
	diffRemoveBgStrong = [3]int{90, 40, 40} // brighter red for changed words

	// Subtle background for whitespace-only changes (collapsed to single line)
	diffWsBg = [3]int{35, 35, 50} // subtle blue-grey tint
)

// computeLCS computes the longest common subsequence of lines
func computeLCS(old, new []string) []string {
	m, n := len(old), len(new)
	if m == 0 || n == 0 {
		return nil
	}

	// Build LCS length table
	dp := make([][]int, m+1)
	for i := range dp {
		dp[i] = make([]int, n+1)
	}

	for i := 1; i <= m; i++ {
		for j := 1; j <= n; j++ {
			if old[i-1] == new[j-1] {
				dp[i][j] = dp[i-1][j-1] + 1
			} else if dp[i-1][j] >= dp[i][j-1] {
				dp[i][j] = dp[i-1][j]
			} else {
				dp[i][j] = dp[i][j-1]
			}
		}
	}

	// Backtrack to find LCS
	lcsLen := dp[m][n]
	if lcsLen == 0 {
		return nil
	}

	lcs := make([]string, lcsLen)
	i, j := m, n
	for i > 0 && j > 0 {
		if old[i-1] == new[j-1] {
			lcsLen--
			lcs[lcsLen] = old[i-1]
			i--
			j--
		} else if dp[i-1][j] >= dp[i][j-1] {
			i--
		} else {
			j--
		}
	}

	return lcs
}

// EditApprovalResult represents the result of batch approval prompt
type EditApprovalResult int

const (
	EditApprovalYes  EditApprovalResult = iota // Apply all changes
	EditApprovalNo                             // Skip all changes
	EditApprovalInfo                           // Show info/about text
)

// PromptBatchApproval asks user to approve all changes with option to see info
// Returns EditApprovalYes, EditApprovalNo, or EditApprovalInfo
// If reprompt is true, clears the line before showing prompt (used after returning from info)
func PromptBatchApproval(hasInfo bool, reprompt bool) EditApprovalResult {
	styles := DefaultStyles()

	// Clear line if reprompting after info
	if reprompt {
		fmt.Print("\r\033[K")
	}

	// Show prompt with or without info option
	if hasInfo {
		fmt.Print("Apply? " + styles.Muted.Render("(Y/n/i)") + " ")
	} else {
		fmt.Print("Apply? " + styles.Muted.Render("(Y/n)") + " ")
	}

	// Set terminal to raw mode to read single keypress
	oldState, err := term.MakeRaw(int(os.Stdin.Fd()))
	if err != nil {
		fmt.Println()
		return EditApprovalYes // default yes on error
	}
	defer term.Restore(int(os.Stdin.Fd()), oldState)

	b := make([]byte, 1)
	os.Stdin.Read(b)

	switch b[0] {
	case 'i', 'I':
		if hasInfo {
			// Don't print anything - we'll reprompt after info view
			return EditApprovalInfo
		}
		// No info available, reject
		fmt.Println("n")
		return EditApprovalNo
	case 'y', 'Y', '\r', '\n':
		fmt.Println("Y")
		return EditApprovalYes
	default:
		// Any other key = no
		fmt.Println("n")
		return EditApprovalNo
	}
}

// ShowEditInfo displays the about/info text in a fullscreen pager
func ShowEditInfo(aboutText string) {
	width, height := getTerminalSize()

	// Create the model
	m := newInfoModel(aboutText, width, height)

	// Get TTY for terminal control
	tty, err := getTTY()
	if err != nil {
		// Fallback to simple display
		fmt.Println()
		fmt.Println(aboutText)
		fmt.Println()
		return
	}
	defer tty.Close()

	p := tea.NewProgram(m,
		tea.WithInput(tty),
		tea.WithOutput(tty),
		tea.WithoutSignalHandler(),
	)

	p.Run()
}

// infoModel is the bubbletea model for fullscreen info display
type infoModel struct {
	viewport viewport.Model
	styles   *Styles
	width    int
	height   int
	content  string
}

func newInfoModel(content string, width, height int) infoModel {
	styles := DefaultStyles()

	vp := NewViewportWithFooter(width, height, 1)

	// Render markdown content
	rendered := renderInfoMarkdown(content, width)
	vp.SetContent(rendered)

	return infoModel{
		viewport: vp,
		styles:   styles,
		width:    width,
		height:   height,
		content:  content,
	}
}

func (m infoModel) Init() tea.Cmd {
	return nil
}

func (m infoModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "q", "Q", "esc", "enter", "i", "I":
			return m, tea.Quit
		case "ctrl+c":
			return m, tea.Quit
		}

	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		ResizeViewportWithFooter(&m.viewport, msg.Width, msg.Height, 1)
		m.viewport.SetContent(renderInfoMarkdown(m.content, m.width))
	}

	var cmd tea.Cmd
	m.viewport, cmd = m.viewport.Update(msg)

	return m, cmd
}

func (m infoModel) View() tea.View {
	footer := m.styles.Footer.Render("↑/↓ scroll • q/Esc/Enter to exit")
	return NewAltScreenMouseView(m.viewport.View() + "\n" + footer)
}

// renderInfoMarkdown renders content with the shared terminal markdown renderer.
func renderInfoMarkdown(content string, width int) string {
	return RenderMarkdownWithOptions(content, width, MarkdownRenderOptions{
		WrapOffset:         2,
		NormalizeTabs:      false,
		NormalizeNewlines:  false,
		EnsureTrailingLine: true,
	})
}
