package clibin

import (
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
)

// Unlike the startup deadline, silence after progress is only advisory. Claude
// may be thinking or retrying; timing out or replaying can duplicate tool work.
// Protected by claudeStartup.mu, alongside the scanner's progress classification.
type claudeActivity struct {
	send     eventSender
	phase    string
	progress time.Time
	tools    int
	warning  *time.Timer
}

func (w *claudeStartup) watchActivity(send eventSender) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.send = send
	if w.phase == "" {
		w.phase = "starting"
	}
	w.noteLocked(w.phase)
}

func (w *claudeStartup) activity() (string, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.send.ch == nil {
		return "", time.Time{}
	}
	if w.tools > 0 {
		return "tool", w.progress
	}
	if w.first != "" && time.Since(w.progress) >= stream.StallTimeout {
		return "quiet", w.progress
	}
	return w.phase, w.progress
}

// Arm once per quiet spell, not once per streamed token. Treat unknown frames,
// pings and rate-limit metadata as neither progress nor a reason to kill the CLI.
func (w *claudeStartup) noteLocked(phase string) {
	w.phase, w.progress = phase, time.Now()
	if w.warning == nil && w.send.ch != nil && w.first != "" && w.tools == 0 {
		w.warning = time.AfterFunc(stream.StallTimeout, w.checkQuiet)
	}
}

func (w *claudeStartup) checkQuiet() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.warning == nil {
		return
	}
	if wait := stream.StallTimeout - time.Since(w.progress); wait > 0 {
		w.warning.Reset(wait)
		return
	}
	w.warning = nil
	if w.tools == 0 {
		text := fmt.Sprintf("Claude Code has reported no progress for %s (last activity: %s). Still waiting.", stream.StallTimeout, w.phase)
		w.send.TrySend(core.Event{Type: core.EventPhase, Text: core.WarningPhasePrefix + text})
	}
}

// The turn owns both edges, including concurrent calls and MCP disconnects.
func (w *claudeStartup) toolStarted() func() {
	w.mu.Lock()
	w.tools++
	w.noteLocked("tool")
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.tools--
		w.noteLocked("waiting_for_model")
	}
}

func (w *claudeStartup) stopActivityLocked() {
	w.send = eventSender{}
	if w.warning != nil {
		w.warning.Stop()
		w.warning = nil
	}
}
