package codemode

import (
	"context"
	"encoding/json"
	"time"
)

// Tool names for the asynchronous lifecycle surface. The legacy Name value in
// package tool remains a separate explicit compatibility path.
const (
	LegacyToolName = "code_mode"
	ExecToolName   = "spawn_script"
	WaitToolName   = "wait_script"
	CancelToolName = "cancel_script"
)

// DefaultOutputTokens is the default visible-output budget for one exec or
// wait observation. The engine applies the same 4-bytes-per-token estimate
// used elsewhere, so the byte conversion is explicit rather than pretending to
// be an exact token count. Images are budgeted separately by count and decoded
// bytes. Retained undelivered output has its own bounded collector cap.
const DefaultOutputTokens = 10000

// MaxOutputTokens bounds one observation's text budget.
const MaxOutputTokens = 100000

// SessionLimits is the resource policy for engine-owned asynchronous cells.
// The heap and the WASM linear memory are deliberately larger than the legacy
// synchronous policy: a 256 MiB QuickJS heap cannot live inside a 128 MiB
// linear memory cap.
var SessionLimits = struct {
	Code, Text, Items, Images, ImageBytes       int
	StateTotal, StateValue, Heap, Linear, Stack int
	RetainBytes                                 int
	CPU, Yield, MaxYield                        time.Duration
}{
	Code:        64 << 10,
	Text:        4 << 20,
	Items:       1024,
	Images:      16,
	ImageBytes:  16 << 20,
	StateTotal:  1 << 20,
	StateValue:  256 << 10,
	Heap:        256 << 20,
	Linear:      512 << 20,
	Stack:       512 << 10,
	RetainBytes: 1 << 20,
	CPU:         2 * time.Second,
	Yield:       60 * time.Second,
	MaxYield:    600 * time.Second,
}

// CellSpec starts one fresh QuickJS cell. The engine owns the context and
// cancels it explicitly; the spec callback runs on the machine goroutine and
// must only copy data.
type CellSpec struct {
	// Context is an optional trusted lifecycle context, already detached from the request.
	Context context.Context
	Memory  *Budget
	Input   Input
	Names   []string
	Host    Host
	Modules Modules
	// Sink receives explicit text/image emissions in order. It may copy or
	// reject an emission (for example an invalid image handle) by returning an
	// error, which fails the cell before any state commit.
	Sink func(kind string, value json.RawMessage) error
	// OnFinish runs exactly once after the machine exits and before waiters see
	// the terminal state. It must not call back into the cell's WASM instance.
	OnFinish func(Result)
}

// Cell is the engine-independent handle for one async QuickJS machine. A cell
// runs in its own goroutine; Cancel is the only path that stops it.
type Cell struct {
	cancel context.CancelFunc
	result Result // set before doneCh closes
	doneCh chan struct{}
}

func newCell(cancel context.CancelFunc) *Cell {
	return &Cell{cancel: cancel, doneCh: make(chan struct{})}
}

// Cancel requests cell cancellation. It never waits for a host tool that
// ignores its context; the engine keeps that call's actual-effect lease.
func (c *Cell) Cancel() { c.cancel() }

// Done is closed after OnFinish has observed the terminal machine result.
func (c *Cell) Done() <-chan struct{} { return c.doneCh }

func (c *Cell) complete(result Result) {
	result.Output = nil // already delivered through Sink
	c.result = result
	close(c.doneCh)
}

// Result returns the machine result once the cell is done.
func (c *Cell) Result() (Result, bool) {
	select {
	case <-c.doneCh:
		return c.result, true
	default:
		return Result{}, false
	}
}
