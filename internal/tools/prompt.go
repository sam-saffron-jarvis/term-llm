package tools

import (
	"sync"

	tea "charm.land/bubbletea/v2"
)

// ApprovalUIHooks allows the TUI to coordinate with approval prompts.
// Set these callbacks before running the ask command to pause/resume the UI.
var (
	approvalMu      sync.Mutex
	OnApprovalStart func() // Called before showing prompt (pause TUI)
	OnApprovalEnd   func() // Called after prompt answered (resume TUI)
)

// AskUserUIHooks allows the TUI to coordinate with ask_user tool prompts.
var (
	askUserMu         sync.Mutex
	OnAskUserStart    func()     // Called before showing ask_user UI (pause TUI)
	OnAskUserEnd      func()     // Called after ask_user UI answered (resume TUI)
	lastAskUserResult string     // Stores the last ask_user summary for TUI to display
	askUserResultMu   sync.Mutex // Protects lastAskUserResult

	// AskUserUIFunc allows custom UI rendering for ask_user prompts.
	// When set, this function is called instead of RunAskUser.
	// This is used for inline rendering in alt screen mode.
	AskUserUIFunc func(questions []AskUserQuestion) ([]AskUserAnswer, error)
)

// SetApprovalHooks sets callbacks for TUI coordination during approval prompts.
func SetApprovalHooks(onStart, onEnd func()) {
	approvalMu.Lock()
	defer approvalMu.Unlock()
	OnApprovalStart = onStart
	OnApprovalEnd = onEnd
}

// ClearApprovalHooks removes the approval hooks.
func ClearApprovalHooks() {
	approvalMu.Lock()
	defer approvalMu.Unlock()
	OnApprovalStart = nil
	OnApprovalEnd = nil
}

// SetAskUserHooks sets callbacks for TUI coordination during ask_user prompts.
func SetAskUserHooks(onStart, onEnd func()) {
	askUserMu.Lock()
	defer askUserMu.Unlock()
	OnAskUserStart = onStart
	OnAskUserEnd = onEnd
}

// SetAskUserUIFunc sets the function to call for ask_user prompts.
// When set, this replaces the default RunAskUser with custom rendering.
func SetAskUserUIFunc(fn func(questions []AskUserQuestion) ([]AskUserAnswer, error)) {
	askUserMu.Lock()
	defer askUserMu.Unlock()
	AskUserUIFunc = fn
}

// ClearAskUserUIFunc removes the custom ask_user UI function.
func ClearAskUserUIFunc() {
	askUserMu.Lock()
	defer askUserMu.Unlock()
	AskUserUIFunc = nil
}

// ClearAskUserHooks removes the ask_user hooks.
func ClearAskUserHooks() {
	askUserMu.Lock()
	defer askUserMu.Unlock()
	OnAskUserStart = nil
	OnAskUserEnd = nil
}

// SetLastAskUserResult stores the summary from the last ask_user execution.
// This should be called by the ask_user UI before signaling completion.
func SetLastAskUserResult(summary string) {
	askUserResultMu.Lock()
	defer askUserResultMu.Unlock()
	lastAskUserResult = summary
}

// GetAndClearAskUserResult retrieves and clears the last ask_user summary.
// Returns empty string if no result was stored.
func GetAndClearAskUserResult() string {
	askUserResultMu.Lock()
	defer askUserResultMu.Unlock()
	result := lastAskUserResult
	lastAskUserResult = ""
	return result
}

// CreateTUIHooks creates start/end hook functions for TUI coordination.
// flushAndWait is called to flush content before releasing terminal.
// prog is the tea.Program to release/restore.
func CreateTUIHooks(prog *tea.Program, flushAndWait func()) (start, end func()) {
	start = func() {
		if flushAndWait != nil {
			flushAndWait()
		}
		prog.ReleaseTerminal()
	}
	end = func() {
		prog.RestoreTerminal()
	}
	return
}
