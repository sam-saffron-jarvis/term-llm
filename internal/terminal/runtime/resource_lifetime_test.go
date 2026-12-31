package tea

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	uv "github.com/charmbracelet/ultraviolet"
)

type quitImmediatelyModel struct{}

func (quitImmediatelyModel) Init() Cmd                 { return Quit }
func (m quitImmediatelyModel) Update(Msg) (Model, Cmd) { return m, nil }
func (quitImmediatelyModel) View() View                { return NewView("ok") }

func TestTraceFileLifetime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tea.trace")
	t.Setenv("TEA_TRACE", path)
	p := NewProgram(quitImmediatelyModel{}, WithInput(nil), WithOutput(io.Discard), WithoutSignalHandler())
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("trace opened before Run: %v", err)
	}
	if _, err := p.Run(); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || len(data) == 0 {
		t.Fatalf("expected trace output during Run, got %d bytes: %v", len(data), err)
	}
	if err := p.logger.(*log.Logger).Output(1, "after Run"); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("writing after Run: got %v, want closed file", err)
	}
}

func TestHandoffPreservesPendingInput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := NewProgram(quitImmediatelyModel{}, WithInput(strings.NewReader("ab")))
		defer p.cancel()
		if err := p.initInputReader(); err != nil {
			t.Fatal(err)
		}
		r := p.inputReader
		<-p.msgs
		synctest.Wait() // The reader has decoded the second key but can't send it.
		p.stopInputReader(true)
		select {
		case msg := <-p.msgs:
			if key, ok := msg.(uv.KeyPressEvent); !ok || key.String() != "b" {
				t.Fatalf("unexpected pending input: %v", msg)
			}
		case <-r.done:
			t.Fatal("lost the pending key during handoff")
		}
		<-r.done
	})
}
