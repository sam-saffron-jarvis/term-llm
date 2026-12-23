package engine

import (
	"fmt"
	"github.com/term-llm/term-llm/internal/llm/core"
	"io"
	"sync"
)

// wrapDebugLoggingStream wraps a stream with debug logging if enabled
func (e *Engine) wrapDebugLoggingStream(inner core.Stream) core.Stream {
	if e.debugLogger == nil {
		return inner
	}
	return &debugLoggingStream{
		inner:  inner,
		logger: e.debugLogger,
	}
}

// debugLoggingStream wraps a stream to log events for debugging
type debugLoggingStream struct {
	inner  core.Stream
	logger DebugLogger
}

func (s *debugLoggingStream) Recv() (core.Event, error) {
	event, err := s.inner.Recv()
	if err == nil {
		s.logger.LogEvent(event)
	}
	return event, err
}

func (s *debugLoggingStream) Close() error {
	return s.inner.Close()
}

// cleanupStream wraps a stream to call provider per-turn cleanup on terminal
// conditions (io.EOF, EventDone, or Close). Used for per-turn resources such
// as CLI-provider prompt/image files. MCP servers and other
// conversation-scoped state are cleaned up elsewhere (runtime eviction).
type cleanupStream struct {
	inner     core.Stream
	cleanup   func()
	closeOnce sync.Once
}

func (s *cleanupStream) Recv() (core.Event, error) {
	event, err := s.inner.Recv()
	// Trigger cleanup on terminal conditions (EOF or EventDone)
	// This ensures cleanup runs even if consumer doesn't call Close()
	if err == io.EOF || (err == nil && event.Type == core.EventDone) {
		if cleanupErr := s.cleanupOnce(); cleanupErr != nil {
			return core.Event{}, cleanupErr
		}
	}
	return event, err
}

func (s *cleanupStream) Close() error {
	err := s.inner.Close()
	if cleanupErr := s.cleanupOnce(); err == nil {
		err = cleanupErr
	}
	return err
}

func (s *cleanupStream) cleanupOnce() (err error) {
	if s.cleanup == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("stream cleanup panic: %v", r)
			}
		}()
		s.cleanup()
	})
	return err
}
