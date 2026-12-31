package tea

import (
	"fmt"
	"os"
	"strconv"
	"time"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/term"
	"github.com/muesli/cancelreader"
)

func (p *Program) suspend() {
	if err := p.releaseTerminal(true); err != nil {
		// If we can't release input, abort.
		return
	}

	if p.suspendFunc != nil {
		p.suspendFunc()
	} else {
		suspendProcess()
	}

	_ = p.RestoreTerminal()
	go p.Send(ResumeMsg{})
}

func (p *Program) initTerminal() error {
	return p.initInput()
}

// restoreTerminalState restores the terminal to the state prior to running the
// Bubble Tea program.
func (p *Program) restoreTerminalState() error {
	// Flush queued commands.
	_ = p.flush()

	return p.restoreInput()
}

// restoreInput restores the tty input to its original state.
func (p *Program) restoreInput() error {
	if p.ttyInput != nil && p.previousTtyInputState != nil {
		if err := term.Restore(p.ttyInput.Fd(), p.previousTtyInputState); err != nil {
			return fmt.Errorf("bubbletea: error restoring console: %w", err)
		}
	}
	if p.ttyOutput != nil && p.previousOutputState != nil {
		if err := term.Restore(p.ttyOutput.Fd(), p.previousOutputState); err != nil {
			return fmt.Errorf("bubbletea: error restoring console: %w", err)
		}
	}
	return nil
}

// Each terminal handoff ends one reader's lifetime, not the program's.
type inputReader struct {
	reader cancelreader.CancelReader
	done   chan struct{}
}

func (p *Program) initInputReader() error {
	p.inputMu.Lock()
	defer p.inputMu.Unlock()
	if p.inputReader != nil || p.ctx.Err() != nil {
		return nil
	}

	cr, err := uv.NewCancelReader(p.input)
	if err != nil {
		return fmt.Errorf("bubbletea: could not create cancelable reader: %w", err)
	}
	drv := uv.NewTerminalReader(cr, p.environ.Getenv("TERM"))
	drv.SetLogger(p.logger)
	r := &inputReader{reader: cr, done: make(chan struct{})}
	p.inputReader = r
	go p.readLoop(r, drv)
	return nil
}

// On handoff interrupt the read, but let already decoded keys reach the
// event loop when it resumes. Only program shutdown cancels event delivery.
func (p *Program) stopInputReader(handoff bool) {
	p.inputMu.Lock()
	r := p.inputReader
	if r == nil {
		p.inputMu.Unlock()
		return
	}
	p.inputReader = nil
	interrupted := r.reader.Cancel()
	p.inputMu.Unlock()

	if interrupted || handoff {
		select {
		case <-r.done:
		case <-time.After(500 * time.Millisecond): //nolint:mnd
			// A broken reader must not block shutdown or terminal handoff.
		}
	}
}

func (p *Program) readLoop(r *inputReader, drv *uv.TerminalReader) {
	if err := drv.StreamEvents(p.ctx, p.msgs); err != nil {
		select {
		case <-p.ctx.Done():
		case p.errs <- err:
		}
	}

	// Close only after the last read, even if the caller stopped waiting.
	// Serialize with Cancel and never detach a replacement reader.
	p.inputMu.Lock()
	if p.inputReader == r {
		p.inputReader = nil
	}
	_ = r.reader.Close()
	close(r.done)
	p.inputMu.Unlock()
}

const (
	defaultWidth  = 80
	defaultHeight = 24
)

// fallbackDimensions replaces a non-positive width or height, which some
// containers, serial consoles and detached PTYs report, with $COLUMNS or
// $LINES from the program environment, or with 80x24.
func (p *Program) fallbackDimensions(width, height int) (int, int) {
	return fallbackDimension(width, p.environ.Getenv("COLUMNS"), defaultWidth),
		fallbackDimension(height, p.environ.Getenv("LINES"), defaultHeight)
}

func fallbackDimension(size int, env string, def int) int {
	if size > 0 {
		return size
	}
	if n, err := strconv.Atoi(env); err == nil && n > 0 {
		return n
	}
	return def
}

// checkResize detects the current size of the output and informs the program
// via a WindowSizeMsg.
func (p *Program) checkResize() {
	if p.ttyOutput == nil {
		// can't query window size
		return
	}

	w, h, err := term.GetSize(p.ttyOutput.Fd())
	if err != nil {
		select {
		case <-p.ctx.Done():
		case p.errs <- err:
		}

		return
	}

	w, h = p.fallbackDimensions(w, h)
	p.width, p.height = w, h
	p.Send(WindowSizeMsg{Width: w, Height: h})
}

// OpenTTY opens the running terminal's TTY for reading and writing.
func OpenTTY() (*os.File, *os.File, error) {
	in, out, err := uv.OpenTTY()
	if err != nil {
		return nil, nil, fmt.Errorf("bubbletea: could not open TTY: %w", err)
	}
	return in, out, nil
}
