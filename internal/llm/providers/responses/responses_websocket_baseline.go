package responses

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"slices"
	"strings"
)

// responsesWebSocketContinuationBaseline records the conversation state a
// WebSocket connection holds after a response: that request's input followed
// by the response's output. A later request whose input starts with exactly
// those items can send only the rest with previous_response_id.
type responsesWebSocketContinuationBaseline struct {
	sessionID    string
	responseID   string
	requestInput [][sha256.Size]byte
	// responseOutputs holds equivalent encodings of the same output. The
	// transcript normally replays the provider's exact output items; a turn
	// rebuilt from text and tool calls produces the normalized form instead.
	responseOutputs [][][sha256.Size]byte
}

func newResponsesWebSocketContinuationBaseline(sessionID, responseID string, requestInput []ResponsesInputItem, responseOutputs ...[]ResponsesInputItem) *responsesWebSocketContinuationBaseline {
	responseID = strings.TrimSpace(responseID)
	if responseID == "" {
		return nil
	}
	// Keep a nonnil, unproven baseline until all fingerprints succeed. A
	// local response must not use the heuristic for imported durable IDs.
	baseline := &responsesWebSocketContinuationBaseline{sessionID: sessionID, responseID: responseID}
	if len(responseOutputs) == 0 {
		return baseline
	}
	requestFingerprints, ok := responsesInputFingerprints(requestInput)
	if !ok {
		return baseline
	}
	outputFingerprints := make([][][sha256.Size]byte, 0, len(responseOutputs))
	for _, output := range responseOutputs {
		if len(output) == 0 {
			continue
		}
		fingerprints, ok := responsesInputFingerprints(output)
		if !ok {
			return baseline
		}
		outputFingerprints = append(outputFingerprints, fingerprints)
	}
	// No output is a valid prefix only when all candidates were empty.
	if len(outputFingerprints) == 0 {
		outputFingerprints = append(outputFingerprints, nil)
	}
	baseline.requestInput = requestFingerprints
	baseline.responseOutputs = outputFingerprints
	return baseline
}

func (h *responsesStreamEventHandler) webSocketContinuationBaseline(sessionID, responseID string, requestInput []ResponsesInputItem) *responsesWebSocketContinuationBaseline {
	if h.hasUnreplayedDiscovery || !h.terminalOutputMatchesReplay() {
		return newResponsesWebSocketContinuationBaseline(sessionID, responseID, requestInput)
	}
	replay := h.ReplayInputItems()
	// Each replayed item produces at most one normalized item, in replay
	// order. A shorter sequence proves only a subset (e.g. text without a
	// hosted search), so only exact replay can prove the complete output.
	if len(h.outputItems) != len(replay) {
		return newResponsesWebSocketContinuationBaseline(sessionID, responseID, requestInput, replay)
	}
	return newResponsesWebSocketContinuationBaseline(sessionID, responseID, requestInput, replay, h.outputItems)
}

func (h *responsesStreamEventHandler) terminalOutputMatchesReplay() bool {
	// Some servers omit the terminal snapshot. When supplied, it can reveal
	// output that never had a done event (and was not recovered as a final).
	if h.terminalOutput == nil {
		return true
	}
	if len(h.terminalOutput) != len(h.replayItemHeaders) {
		return false
	}
	for i, item := range h.terminalOutput {
		if replay := h.replayItemHeaders[i]; replay.Type != item.Type || replay.ID != item.ID {
			return false
		}
	}
	return true
}

func responsesInputFingerprints(items []ResponsesInputItem) ([][sha256.Size]byte, bool) {
	fingerprints := make([][sha256.Size]byte, len(items))
	for i, item := range items {
		raw, err := json.Marshal(item)
		if err != nil {
			return nil, false
		}
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.UseNumber()
		var normalized any
		if err := decoder.Decode(&normalized); err != nil {
			return nil, false
		}
		canonical, err := json.Marshal(normalized)
		if err != nil {
			return nil, false
		}
		fingerprints[i] = sha256.Sum256(canonical)
	}
	return fingerprints, true
}

func (b *responsesWebSocketContinuationBaseline) incrementalSuffix(sessionID, responseID string, current []ResponsesInputItem) ([]ResponsesInputItem, bool) {
	if b == nil || b.sessionID != sessionID || b.responseID != responseID || len(b.responseOutputs) == 0 {
		return nil, false
	}
	currentFingerprints, ok := responsesInputFingerprints(current)
	if !ok || !hasFingerprintPrefix(currentFingerprints, b.requestInput) {
		return nil, false
	}
	rest := currentFingerprints[len(b.requestInput):]
	longest := -1
	for _, output := range b.responseOutputs {
		if len(output) > longest && hasFingerprintPrefix(rest, output) {
			longest = len(output)
		}
	}
	if longest < 0 {
		return nil, false
	}
	return append([]ResponsesInputItem(nil), current[len(b.requestInput)+longest:]...), true
}

func hasFingerprintPrefix(items, prefix [][sha256.Size]byte) bool {
	return len(items) >= len(prefix) && slices.Equal(items[:len(prefix)], prefix)
}

func (c *ResponsesClient) finalizeWebSocketStreamState(parentCtx context.Context, conn *responsesWebSocketConnection, handler *responsesStreamEventHandler, wireReq ResponsesRequest, fullRequestInput []ResponsesInputItem) bool {
	if wireReq.ephemeralAudio {
		// Close the socket after an ephemeral-audio turn so connection-local
		// server state cannot retain the microphone clip for later turns.
		c.discardWebSocketLocked()
		return false
	}
	if handler.recoveredIncomplete {
		c.wsContinuationBaseline = nil
		conn.finishResponse()
		c.recordWebSocketLastRequestLocked(wireReq)
		return false
	}
	lastResponseID, _, stateSessionID := c.responseState()
	if stateSessionID == wireReq.SessionID {
		c.wsContinuationBaseline = handler.webSocketContinuationBaseline(wireReq.SessionID, lastResponseID, fullRequestInput)
	} else {
		c.wsContinuationBaseline = nil
	}
	retainedForTool := stateSessionID == wireReq.SessionID && conn.retainForToolContinuation(parentCtx, lastResponseID, handler.FunctionCallIDs())
	if !retainedForTool {
		conn.finishResponse()
	}
	c.recordWebSocketLastRequestLocked(wireReq)
	return retainedForTool
}

func (c *ResponsesClient) recordWebSocketLastRequestLocked(wireReq ResponsesRequest) {
	lastReq := wireReq
	// Future continuation checks only compare non-input request metadata. Do
	// not rebuild or retain the full transcript during local tool execution.
	lastReq.Input = nil
	lastReq.Messages, lastReq.video = nil, nil
	lastReq.PreviousResponseID = ""
	c.wsLastRequest = &lastReq
}
