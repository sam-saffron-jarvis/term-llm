package serve

import (
	"context"
	"errors"
	"io"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

func (rt *serveRuntime) consumeRunStream(runCtx, persistCtx context.Context, req core.Request, persistence *serveRunPersistence, onEvent func(core.Event) error) (_ serveRunResult, streamErr error, _ bool) {
	result := serveRunResult{}
	rt.startStats(req.Model)
	defer func() { rt.finishRuntimeStream(runCtx, streamErr) }()
	if persistence.persisted {
		runCtx = session.WithModelSelectionRecording(selectionFenceContext(runCtx), rt.store, req.SessionID)
	}
	stream, err := rt.engine.Stream(runCtx, req)
	if err != nil {
		rt.persistRunError(persistCtx, req.SessionID, persistence.persisted, err)
		return serveRunResult{}, err, false
	}
	defer stream.Close()

	sawDone := false
	for {
		event, recvErr := stream.Recv()
		if recvErr == io.EOF {
			return result, nil, false
		}
		// Once EventDone has been delivered the turn is complete. A request
		// context cancelled afterwards (for example a client that disconnects on
		// the final event) can still surface from Recv while the engine tears
		// down; that is the end of the stream, not a failed turn.
		if recvErr != nil && sawDone && runCtx.Err() != nil && (errors.Is(recvErr, context.Canceled) || errors.Is(recvErr, context.DeadlineExceeded)) {
			return result, nil, false
		}
		if recvErr != nil {
			rt.persistRunError(persistCtx, req.SessionID, persistence.persisted, recvErr)
			return result, recvErr, false
		}
		if event.Type == core.EventDone {
			sawDone = true
		}
		rt.recordRuntimeEvent(event)
		if onEvent != nil {
			if err := onEvent(event); err != nil {
				rt.persistRunError(persistCtx, req.SessionID, persistence.persisted, err)
				return result, err, false
			}
		}
		rt.updateInterruptFromEvent(event)
		suspensionHandled, err := rt.accumulateRunEvent(persistCtx, persistence, event, &result)
		if err != nil {
			return result, err, suspensionHandled
		}
	}
}

// Hosted web runs carry lifecycle ownership separately from transcript writes.
func selectionFenceContext(ctx context.Context) context.Context {
	if run := responseRunFromContext(ctx); run != nil {
		run.mu.Lock()
		fence := session.ResponseRunFence{ResponseID: run.id, OwnerInstanceID: run.ownerInstanceID, FencingToken: run.fencingToken}
		run.mu.Unlock()
		return session.WithResponseRunFence(ctx, fence)
	}
	return ctx
}
