package serve

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/liveclient"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/restart"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	liveTextLimitBytes         = 8 << 10
	liveEventHistoryLimit      = 512
	liveSubscriberBuffer       = 64
	liveIdleCheckInterval      = 15 * time.Second
	liveStartTimeout           = 45 * time.Second
	liveAudioAttachTimeout     = 20 * time.Second
	liveAudioWriteTimeout      = 10 * time.Second
	liveAudioPongTimeout       = 45 * time.Second
	liveAudioPingInterval      = 15 * time.Second
	liveAudioFrameLimitBytes   = 64 << 10
	liveAudioSSEChunkBytes     = 24 << 10
	liveDiagnosticsMaxBytes    = 8 << 10
	liveDiagnosticsMaxCount    = 256
	liveDiagnosticsMinGap      = time.Second
	liveBindingAnnounceTimeout = 10 * time.Second
	liveSwitchBodyLimitBytes   = 4 << 10
	// liveDelegationContextLimitBytes bounds the client's device-capability hint.
	// It is client-authored prompt text that stays in the voice model's
	// instructions for the whole call, so it is kept to a short paragraph.
	liveDelegationContextLimitBytes = 2 << 10
	// liveDelegationResultLimitBytes bounds one client delegation result. Larger
	// output would be wasted: delegationWriter truncates to its head/tail policy
	// before any of it is spoken.
	liveDelegationResultLimitBytes = 64 << 10
	// liveClientDelegationResendInterval re-publishes a pending request. The event
	// ring holds 512 events and carries every interim transcript, so one publish is
	// not a guaranteed delivery to a client that reconnects late.
	liveClientDelegationResendInterval = 15 * time.Second
	liveClientDelegationTimeout        = 5 * time.Minute
	// liveClientDelegationHistoryLimit bounds the answered delegations kept per
	// call for idempotent replay. Delegations run one at a time, so this is a long
	// history in practice.
	liveClientDelegationHistoryLimit = 64
)

// Delegation execution modes for POST /v1/live/sessions. An unknown mode is
// rejected rather than defaulted: a client that asks for a mode this host does
// not implement must learn that, not silently get the other one.
const (
	liveDelegationModeServer = "server"
	liveDelegationModeClient = "client"
)

// Live event types streamed to the browser for one live call.
const (
	liveEventStarted        = "live.started"
	liveEventTranscript     = "live.transcript"
	liveEventDelegation     = "live.delegation"
	liveEventInterrupted    = "live.interrupted"
	liveEventError          = "live.error"
	liveEventEnded          = "live.ended"
	liveEventSessionChanged = "live.session_changed"
	// liveEventDelegationRequested asks the authenticated client that owns this
	// call to execute one delegation. It is published only in client delegation
	// mode and never replaces the controller-owned live.delegation lifecycle.
	liveEventDelegationRequested = "live.delegation_requested"
	// liveEventToolCallsRequested asks the client that declared page tools for
	// this call to run the ones a delegated turn stopped on. It is published only
	// in server delegation mode, inside a delegation that is already running.
	liveEventToolCallsRequested = "live.tool_calls_requested"
	liveEventToolCallsCancelled = "live.tool_calls_cancelled"
)

// liveConfig returns the effective live settings.
func (s *serveServer) liveConfig() config.LiveConfig {
	if s == nil || s.cfgRef == nil {
		return config.LiveConfig{}
	}
	return s.cfgRef.Live
}

// liveFeatureEnabled reports whether live sessions may be started at all.
// Provider readiness is checked separately because it can change at runtime.
func (s *serveServer) liveFeatureEnabled() bool {
	if s == nil || !s.cfg.ui || s.sessionMgr == nil {
		return false
	}
	return s.liveConfig().Enabled
}

// liveCapability describes live support for /v1/capabilities.
func (s *serveServer) liveCapability(ctx context.Context) map[string]any {
	cfg := s.liveConfig()
	capabilities := live.ConfigCapabilities(cfg)
	transport := "webrtc"
	if capabilities.Provider == config.LiveProviderGemini {
		// Browser WebSockets cannot traverse an existing reverse Hub connector.
		// Ordinary streamed HTTP can, and remains usable for direct nodes too.
		transport = "http_pcm"
	}
	enabled := false
	if s.liveFeatureEnabled() {
		if p, err := s.liveProvider(); err == nil && p.Ready(ctx) == nil {
			enabled = true
		}
	}
	// delegation_modes is additive and "version" deliberately stays at 3: the web
	// UI reads that number and gains nothing from client-owned delegation.
	return map[string]any{
		"enabled": enabled, "provider": capabilities.Provider, "model": capabilities.Model,
		"transport": transport, "version": 3,
		"video":            enabled && capabilities.Video,
		"delegation_modes": []string{liveDelegationModeServer, liveDelegationModeClient},
	}
}

type liveStartRequest = linkeddevices.LiveStartRequest

type liveTextRequest struct {
	Text string `json:"text"`
}

type liveSessionSwitchRequest struct {
	SessionID string `json:"session_id"`
}

type liveBrowserDiagnostics struct {
	Sequence           int64   `json:"sequence"`
	ElapsedMS          float64 `json:"elapsed_ms"`
	AudioContextState  string  `json:"audio_context_state"`
	StreamOpen         bool    `json:"stream_open"`
	PacketsReceived    int64   `json:"packets_received"`
	BytesReceived      int64   `json:"bytes_received"`
	PacketsScheduled   int64   `json:"packets_scheduled"`
	PacketsEnded       int64   `json:"packets_ended"`
	PlaybackQueuedSecs float64 `json:"playback_queued_seconds"`
	Underruns          int64   `json:"underruns"`
	FlushInterrupts    int64   `json:"flush_interrupts"`
	FlushBufferResets  int64   `json:"flush_buffer_resets"`
	InputPackets       int64   `json:"input_packets"`
	InputBytes         int64   `json:"input_bytes"`
	InputQueueDrops    int64   `json:"input_queue_drops"`
	PostCount          int64   `json:"post_count"`
	PostErrors         int64   `json:"post_errors"`
	PostLatencyTotalMS float64 `json:"post_latency_total_ms"`
	PostLatencyMaxMS   float64 `json:"post_latency_max_ms"`
	PostInflight       int64   `json:"post_inflight"`
	InputSilenceMS     float64 `json:"input_silence_ms"`
	OutputSilenceMS    float64 `json:"output_silence_ms"`
}

func (d liveBrowserDiagnostics) valid() bool {
	const dayMS = float64((24 * time.Hour) / time.Millisecond)
	const tenMinutesMS = float64((10 * time.Minute) / time.Millisecond)
	if d.Sequence < 0 || d.Sequence > 1_000_000 || !liveDiagnosticNumber(d.ElapsedMS, dayMS) ||
		!liveDiagnosticNumber(d.PlaybackQueuedSecs, 60) || !liveDiagnosticNumber(d.PostLatencyTotalMS, dayMS) ||
		!liveDiagnosticNumber(d.PostLatencyMaxMS, tenMinutesMS) ||
		!liveDiagnosticNumber(d.InputSilenceMS, dayMS) || !liveDiagnosticNumber(d.OutputSilenceMS, dayMS) {
		return false
	}
	for _, count := range []int64{d.PacketsReceived, d.BytesReceived, d.PacketsScheduled, d.PacketsEnded, d.Underruns,
		d.FlushInterrupts, d.FlushBufferResets, d.InputPackets, d.InputBytes, d.InputQueueDrops, d.PostCount, d.PostErrors, d.PostInflight} {
		if count < 0 || count > 1_000_000_000 {
			return false
		}
	}
	switch d.AudioContextState {
	case "running", "suspended", "interrupted", "closed", "unknown":
		return true
	default:
		return false
	}
}

func liveDiagnosticNumber(value, maximum float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0) && value >= 0 && value <= maximum
}

// handleLiveSessions starts a live voice call bound to a chat session.
func (s *serveServer) handleLiveSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	if !s.liveFeatureEnabled() {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live voice is not enabled")
		return
	}
	request, ok := s.decodeLiveStart(w, r)
	if !ok {
		return
	}
	offer := request.SDP
	delegationMode, delegationContext, err := request.Delegation(liveDelegationContextLimitBytes)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	clientTools, err := liveclient.StartClientTools(delegationMode, request.ClientTools)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	sessionID := strings.TrimSpace(request.SessionID)
	if sessionID == "" {
		sessionID = resolveRequestSessionID(r)
	}
	if sessionID == "" {
		sessionID = session.NewID()
	}
	if err := s.validateRequestSessionID(r.Context(), sessionID); err != nil {
		status, errorType, message := sessionIDErrorResponse(err)
		writeOpenAIError(w, status, errorType, message)
		return
	}

	provider, err := s.liveProvider()
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", err.Error())
		return
	}
	if err := provider.Ready(r.Context()); err != nil {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live voice is unavailable: "+err.Error())
		return
	}

	liveID := "live_" + session.NewID()
	record := newLiveSession(liveID, sessionID)
	record.capabilities = live.ConfigCapabilities(s.liveConfig())
	record.delegationMode, record.delegationContext = delegationMode, delegationContext
	record.clientTools = clientTools
	record.audioHandover.SetEnabled(request.AudioHandover)
	record.linkedOwner = linkeddevices.NewLiveOwner(r)
	record.ownerWeb = s.ownerWebHistory(r.Context(), isFirstPartyUIResponseRequest(r))
	if err := s.registerLiveSession(record); err != nil {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", err.Error())
		return
	}

	record.linkedOwner.Watch(func(ctx context.Context) { s.stopLiveSession(ctx, record.id, "linked-device-disconnect") })
	startCtx, cancel := linkeddevices.LiveStartContext(r, liveStartTimeout)
	defer cancel()
	opts := s.liveSessionOptions(startCtx, sessionID, record.capabilities, record.delegationContext)
	opts.LiveID = liveID
	var frameTarget string
	if request.FrameHandover && s.liveConfig().Video.Frames && record.capabilities.Provider == config.LiveProviderChatGPT &&
		record.linkedOwner == nil && delegationMode != liveDelegationModeClient {
		settings := s.persistedRuntimeSettings(startCtx, sessionID, "")
		// A built-in name can be mapped to a different provider type.
		pc := s.cfgRef.Providers[settings.provider]
		if string(config.InferProviderType(settings.provider, pc.Type)) == settings.provider {
			frameTarget = record.vision.Enable(settings.provider, settings.model)
		}
		if frameTarget != "" {
			opts.Context += live.FrameContext
		}
	}
	providerSession, err := provider.Start(startCtx, offer, opts)
	if err != nil {
		s.removeLiveSession(liveID)
		writeOpenAIError(w, http.StatusBadGateway, "server_error", "could not start the live session: "+err.Error())
		return
	}

	if !s.startLiveController(record, providerSession) {
		// Negotiation may succeed after Stop or shutdown removed the reservation.
		// Teardown must not depend on the original HTTP request still being alive.
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if err := providerSession.Close(closeCtx); err != nil {
			log.Printf("[live] close cancelled startup %s: %v", liveID, err)
		}
		writeOpenAIError(w, http.StatusConflict, "conflict_error", "the live session was cancelled while starting")
		return
	}

	w.Header().Set("x-session-id", sessionID)
	response := map[string]any{
		"live_id": liveID, "session_id": sessionID, "transport": "webrtc", "sdp": providerSession.AnswerSDP(),
		// Echoed so a client can tell it got the mode it asked for, not assume it.
		"delegation_mode": delegationMode,
	}
	if frameTarget != "" {
		response["frame_target"] = frameTarget
	}
	if record.audioHandover.Enabled() {
		response["audio_handover"] = true
	}
	if _, ok := providerSession.(live.PCMSession); ok {
		if enabled, _ := s.liveDebugOptions(); enabled {
			response["diagnostics"] = true
		}
		token, err := record.issueAudioToken(time.Now(), liveAudioAttachTimeout)
		if err != nil {
			s.stopLiveSession(context.Background(), liveID, "audio-token")
			writeOpenAIError(w, http.StatusInternalServerError, "server_error", "could not authorize the live audio transport")
			return
		}
		if request.AudioTransport == "http_pcm" {
			response["transport"] = "http_pcm"
			response["audio_capability"] = token
		} else {
			// Keep the direct WebSocket media path for older/direct clients. New
			// clients request HTTP PCM because reverse Hub tunnels do not carry
			// WebSocket upgrades or bidirectional streaming request bodies.
			response["transport"] = "websocket_pcm"
			response["audio_url"] = fmt.Sprintf("%s/v1/live/sessions/%s/audio?token=%s", s.cfg.basePath, liveID, token)
		}
		go s.watchLiveAudioAttachment(record)
	}
	writeJSON(w, http.StatusOK, response)
}

// handleLiveSessionByID serves every per-call route: DELETE, /text, /session,
// /events, the audio transports, /diagnostics, /client_tools, one client
// delegation result, and one round of page tool results.
func (s *serveServer) handleLiveSessionByID(w http.ResponseWriter, r *http.Request) {
	if !s.allowLinkedLiveRequest(w, r) {
		return
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/live/sessions/"), "/")
	if path == "" {
		s.handleLiveSessions(w, r)
		return
	}
	liveID, action, _ := strings.Cut(path, "/")
	liveID = strings.TrimSpace(liveID)
	if liveID == "" {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		return
	}
	switch action {
	case "":
		if r.Method != http.MethodDelete {
			w.Header().Set("Allow", http.MethodDelete)
			writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
			return
		}
		s.stopLiveSession(r.Context(), liveID, "client")
		writeJSON(w, http.StatusOK, map[string]any{"live_id": liveID, "status": "ended"})
	case "text":
		s.handleLiveSessionText(w, r, liveID)
	case "session":
		s.handleLiveSessionSwitch(w, r, liveID)
	case "events":
		s.handleLiveSessionEvents(w, r, liveID)
	case "audio":
		s.handleLiveSessionAudio(w, r, liveID)
	case "audio/output":
		s.handleLiveSessionAudioOutput(w, r, liveID)
	case "audio/input":
		s.handleLiveSessionAudioInput(w, r, liveID)
	case "frames":
		if record, ok := s.lookupLiveSession(liveID); ok {
			record.vision.Upload(w, r)
		} else {
			writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		}
	case "diagnostics":
		s.handleLiveSessionDiagnostics(w, r, liveID)
	case "client_tools":
		s.handleLiveClientTools(w, r, liveID)
	default:
		s.handleLiveResultRoute(w, r, liveID, action)
	}
}

// handleLiveResultRoute serves the client result paths. The split in
// handleLiveSessionByID keeps the whole remainder in one string, so
// "delegations/{delegation_id}/result" and "tool_calls/{request_id}/result" are
// parsed here rather than by adding a second Cut to every other action.
func (s *serveServer) handleLiveResultRoute(w http.ResponseWriter, r *http.Request, liveID, action string) {
	for _, route := range []struct {
		prefix, missing string
		handle          func(http.ResponseWriter, *http.Request, string, string)
	}{
		{"delegations/", "live delegation not found", s.handleLiveDelegationResult},
		{"tool_calls/", "live tool call request not found", s.handleLiveToolCallsResult},
	} {
		rest, ok := strings.CutPrefix(action, route.prefix)
		if !ok {
			continue
		}
		if id, ok := strings.CutSuffix(rest, "/result"); ok {
			route.handle(w, r, liveID, id)
			return
		}
		if route.prefix == "delegations/" {
			if id, ok := strings.CutSuffix(rest, "/audio"); ok {
				s.handleLiveDelegationAudio(w, r, liveID, id)
				return
			}
		}
		// The call exists; it is the result sub-path that does not. Naming the
		// right entity keeps a client from retrying the call id.
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", route.missing)
		return
	}
	writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
}

func (s *serveServer) handleLiveSessionText(w http.ResponseWriter, r *http.Request, liveID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	record, ok := s.lookupLiveSession(liveID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		return
	}
	var request liveTextRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, liveTextLimitBytes)).Decode(&request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body: "+err.Error())
		return
	}
	if strings.TrimSpace(request.Text) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "text is required")
		return
	}
	controller, _ := record.running()
	if controller == nil {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", "the live session is still starting")
		return
	}
	// Some providers publish a synthetic delegation before AppendUserText returns.
	record.audioHandover.MarkTypedInput()
	if err := controller.AppendUserText(r.Context(), request.Text); err != nil {
		record.audioHandover.ClearTypedInput()
		writeOpenAIError(w, http.StatusBadGateway, "server_error", err.Error())
		return
	}
	record.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleLiveSessionSwitch moves a live call to another chat session. It shares
// switchLiveSession with the voice tool, so both consumers apply the same
// validation.
func (s *serveServer) handleLiveSessionSwitch(w http.ResponseWriter, r *http.Request, liveID string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	record, ok := s.lookupLiveSession(liveID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		return
	}
	var request liveSessionSwitchRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, liveSwitchBodyLimitBytes)).Decode(&request); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid request body: "+err.Error())
		return
	}
	target, err := s.switchLiveSession(r.Context(), record, request.SessionID)
	if err != nil {
		status, errorType, message := liveSwitchErrorResponse(err)
		writeOpenAIError(w, status, errorType, message)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"live_id": liveID, "session_id": target.SessionID, "session_number": target.Number,
		"title": target.Title, "no_op": target.NoOp,
	})
}

// liveSwitchErrorResponse maps shared switch failures to HTTP. Internal
// failures keep their details out of the response body.
func liveSwitchErrorResponse(err error) (int, string, string) {
	switch {
	case errors.Is(err, errLiveCallEnded):
		return http.StatusConflict, "conflict_error", err.Error()
	case errors.Is(err, errLiveSwitchInvalidTarget):
		return http.StatusBadRequest, "invalid_request_error", err.Error()
	default:
		log.Printf("[live] session switch failed: %v", err)
		return http.StatusInternalServerError, "server_error", "could not switch the live session"
	}
}

func (s *serveServer) handleLiveSessionEvents(w http.ResponseWriter, r *http.Request, liveID string) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeOpenAIError(w, http.StatusMethodNotAllowed, "invalid_request_error", "method not allowed")
		return
	}
	record, ok := s.lookupLiveSession(liveID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live session not found")
		return
	}
	restart.Passive(r.Context())
	if _, ok := w.(http.Flusher); !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "server_error", "streaming is unsupported")
		return
	}
	flushController := http.NewResponseController(w)
	w = newStreamingResponseWriter(w, serveStreamWriteTimeout)
	after, _ := strconv.Atoi(r.URL.Query().Get("after"))
	replay, subscriberID, events, ended := record.subscribe(after)
	if events != nil {
		defer record.unsubscribe(subscriberID)
	}
	setSSEHeaders(w)
	if err := flushLiveSSEResponse(flushController); err != nil {
		return
	}
	writeEvent := func(event liveSessionEvent) bool {
		return !record.clientToolEventDeliverable(event) || writeLiveSessionEvent(w, flushController, event)
	}
	for _, event := range replay {
		if !writeEvent(event) {
			return
		}
	}
	if ended {
		return
	}
	heartbeat := time.NewTicker(serveEventHeartbeat)
	defer heartbeat.Stop()
	for {
		select {
		case event, open := <-events:
			if !open {
				if record.subscriberOverflowed(subscriberID) {
					log.Printf("[live] session %s subscriber %d fell behind; reconnecting from replay", liveID, subscriberID)
				}
				return
			}
			if !writeEvent(event) {
				return
			}
			if event.Type == liveEventEnded {
				return
			}
		case <-heartbeat.C:
			// Keepalive writes use the same per-write deadline as event writes. A
			// write timeout or disconnect ends this handler instead of leaving a
			// heartbeat goroutine retrying a dead client forever.
			if !writeLiveSSEKeepalive(w, flushController) {
				return
			}
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		}
	}
}

// writeLiveSessionEvent emits one buffered session event in SSE framing. It
// reports false once the client can no longer receive events, which ends the
// stream instead of retrying a dead connection.
func writeLiveSessionEvent(w io.Writer, controller *http.ResponseController, event liveSessionEvent) bool {
	data, err := json.Marshal(event.Data)
	if err != nil {
		return false
	}
	if _, err := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", event.Sequence, event.Type, data); err != nil {
		return false
	}
	return flushLiveSSEResponse(controller) == nil
}

// writeLiveSSEKeepalive emits an SSE comment so idle streams keep proxies and
// browsers from closing the response. It reports false when the client is gone.
func writeLiveSSEKeepalive(w io.Writer, controller *http.ResponseController) bool {
	if _, err := io.WriteString(w, ": ping\n\n"); err != nil {
		return false
	}
	return flushLiveSSEResponse(controller) == nil
}

// flushLiveSSEResponse preserves flush errors, which http.Flusher cannot expose,
// while applying the same bounded write window as ordinary SSE writes. Some
// synthetic or proxied writers do not support deadlines; they still flush, but
// callers must not assume a timeout exists in that case.
func flushLiveSSEResponse(controller *http.ResponseController) error {
	deadlineSet := false
	if err := controller.SetWriteDeadline(time.Now().Add(serveStreamWriteTimeout)); err == nil {
		deadlineSet = true
	} else if !errors.Is(err, http.ErrNotSupported) {
		return err
	}
	if deadlineSet {
		defer func() { _ = controller.SetWriteDeadline(time.Time{}) }()
	}
	return controller.Flush()
}

// observe turns controller updates into browser events. Events that describe the
// call's binding carry session_id: the event ring buffer is bounded, so a
// reconnecting tab must be able to recover the current binding from any later
// event instead of relying on live.session_changed still being buffered. Those
// events are published through appendBindingEvent so the id they carry is the
// binding as of their sequence number, never an older snapshot.
func (l *liveSession) observe(update live.Update) {
	switch update.Kind {
	case live.UpdateStarted:
		l.appendBindingEvent(liveEventStarted, nil)
	case live.UpdateTranscript:
		if strings.EqualFold(update.Role, "user") && strings.TrimSpace(update.Text) != "" {
			l.audioHandover.ClearTypedInput()
		}
		l.appendEvent(liveEventTranscript, map[string]any{
			"role": update.Role, "text": update.Text, "final": update.Final, "interim": update.Interim,
		})
	case live.UpdateDelegation:
		switch update.State {
		case live.DelegationFailed, live.DelegationRefused, live.DelegationDone:
			l.consumeDelegationAudio(update.DelegationID)
		}
		data := map[string]any{"delegation_id": update.DelegationID, "state": string(update.State)}
		if strings.TrimSpace(update.Text) != "" {
			data["text"] = update.Text
		}
		l.appendBindingEvent(liveEventDelegation, data)
	case live.UpdateInterrupted:
		l.appendEvent(liveEventInterrupted, map[string]any{})
	case live.UpdateError:
		l.appendEvent(liveEventError, map[string]any{"message": update.Text})
	case live.UpdateEnded:
		l.appendEvent(liveEventEnded, map[string]any{})
	}
}

// startLiveController publishes and starts the controller under the same lock
// that removes its reservation. Stop can therefore see either no controller
// (startup must close the provider) or a fully started, safe-to-close controller.
// In particular, Controller.Start must finish its WaitGroup setup before Close.
func (s *serveServer) startLiveController(record *liveSession, providerSession live.Session) bool {
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if s.liveClosed || s.liveSessions[record.id] != record {
		return false
	}
	controllerCtx, controllerCancel := context.WithCancel(context.Background())
	// The delegator is chosen by the call's mode and never changes afterwards.
	var delegator live.Delegator = &serveLiveDelegator{server: s, live: record}
	if record.delegationMode == liveDelegationModeClient {
		delegator = &serveLiveClientDelegator{
			server: s, live: record,
			resendInterval: liveClientDelegationResendInterval,
			timeout:        liveClientDelegationTimeout,
		}
	}
	options := live.ControllerOptions{
		Session:   providerSession,
		Delegator: delegator,
		Observer:  record.observe,
	}
	// Without a router every delegation is ordinary work for the bound session,
	// which is exactly the behaviour before the control plane existed. Leaving the
	// field nil is the whole of "off": no fast-model turn is made, nothing is
	// triaged, and no code path downstream behaves differently.
	liveCfg := s.liveConfig()
	if liveCfg.RouterEnabled() {
		switch liveCfg.ControlPlane {
		case config.LiveControlPlaneAgent:
			options.Router = &serveLiveControlExecutor{server: s, live: record}
		case config.LiveControlPlaneClassify:
			options.Router = s.newLiveClassifyRouter(record)
		}
	}
	controller := live.NewController(options)
	record.mu.Lock()
	record.providerSession = providerSession
	record.voiceSession, _ = providerSession.(live.VoiceSession)
	record.pcmSession, _ = providerSession.(live.PCMSession)
	record.capabilities.CanSetVoice = record.voiceSession != nil
	record.controller, record.cancel = controller, controllerCancel
	record.mu.Unlock()
	controller.Start(controllerCtx)
	go s.watchLiveIdle(record)
	return true
}

// Live switch failures. Both the voice tool and the HTTP endpoint map these to
// their own transport errors, so validation never diverges between them.
var (
	// errLiveSwitchInvalidTarget rejects a selector that is missing, unknown, or
	// not a switchable chat session.
	errLiveSwitchInvalidTarget = errors.New("invalid live switch target")
	// errLiveCallEnded rejects a switch on a call that is tearing down.
	errLiveCallEnded = errors.New("the live call has ended")
)

// liveSwitchTarget is a validated destination for a voice or UI rebind.
type liveSwitchTarget struct {
	SessionID    string
	Number       int64
	Title        string
	Project      string
	Archived     bool
	Running      bool
	RunningTask  string
	NoOp         bool
	LastActivity time.Time
}

// resolveLiveSwitchTarget validates a switch selector against the durable store
// with no live locks held. Only a durable session number or an exact session id
// is accepted: mapping "the reflow one" to a session is the calling agent's job
// (session_directory first, then confirm), so a misheard word can never move the
// call. A truncated id is exactly such a mishearing — it is rejected rather than
// resolved, because the store's prefix lookup returns the newest match with no
// uniqueness check and would silently bind the call to a different session.
func (s *serveServer) resolveLiveSwitchTarget(ctx context.Context, selector string) (liveSwitchTarget, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return liveSwitchTarget{}, fmt.Errorf("%w: a session number or session id is required", errLiveSwitchInvalidTarget)
	}
	if s == nil || s.store == nil {
		return liveSwitchTarget{}, errors.New("the session store is unavailable")
	}
	var (
		sess *session.Session
		err  error
	)
	if number, parseErr := strconv.ParseInt(strings.TrimPrefix(selector, "#"), 10, 64); parseErr == nil {
		sess, err = s.store.GetByNumber(ctx, number)
	} else {
		sess, err = s.store.Get(ctx, selector)
	}
	if err != nil {
		return liveSwitchTarget{}, fmt.Errorf("look up chat session %q: %w", selector, err)
	}
	if sess == nil {
		return liveSwitchTarget{}, fmt.Errorf("%w: no chat session matches %q", errLiveSwitchInvalidTarget, selector)
	}
	if sess.IsSubagent || strings.TrimSpace(sess.ParentID) != "" {
		// IsSubagent is a transient in-process flag; a durable parent link is the
		// stored form of the same "machine-generated child session" exclusion the
		// sidebar, search, and session_directory (ExcludeSubagents) apply, so a
		// rejected target is also one the directory can never offer. A parented
		// fork is not necessarily a subagent, so the message names both forms.
		return liveSwitchTarget{}, fmt.Errorf("%w: chat session %s is a child session (subagent or fork) and cannot be driven by voice", errLiveSwitchInvalidTarget, sess.ID)
	}
	lastActivity := sess.UpdatedAt
	if lastActivity.IsZero() {
		lastActivity = sess.CreatedAt
	}
	return liveSwitchTarget{
		SessionID: sess.ID, Number: sess.Number, Title: sess.PreferredShortTitle(),
		Project: sess.ProjectName, Archived: sess.Archived, LastActivity: lastActivity,
	}, nil
}

// switchLiveSession validates and performs one rebind for a live call. The voice
// tool and the HTTP endpoint both call this, so they share one validation path
// and cannot disagree about the binding.
func (s *serveServer) switchLiveSession(ctx context.Context, record *liveSession, selector string) (liveSwitchTarget, error) {
	if record == nil {
		return liveSwitchTarget{}, errLiveCallEnded
	}
	target, err := s.resolveLiveSwitchTarget(ctx, selector)
	if err != nil {
		return liveSwitchTarget{}, err
	}
	// Running state is read before the rebind: the caller must warn that the next
	// spoken request is routed as guidance to the target's running task instead
	// of being answered.
	if running := s.runningSessionIDs(ctx); running[target.SessionID] {
		target.Running = true
		target.RunningTask = s.lastUserMessageText(ctx, target.SessionID)
	}
	previous, err := s.rebindLiveSession(record, target)
	if err != nil {
		return liveSwitchTarget{}, err
	}
	target.NoOp = previous == target.SessionID
	if !target.NoOp {
		s.announceLiveBinding(ctx, record, target)
	}
	return target, nil
}

// lastUserMessageText returns the newest user-visible user request, so the agent
// can describe what a running session is working on.
func (s *serveServer) lastUserMessageText(ctx context.Context, sessionID string) string {
	if s == nil || s.store == nil || sessionID == "" {
		return ""
	}
	messages, err := s.getSessionMessagesPageDescending(ctx, sessionID, 0, 20)
	if err != nil {
		return ""
	}
	for _, message := range messages {
		if message.Role != core.RoleUser {
			continue
		}
		if text := strings.TrimSpace(message.DisplayText()); text != "" {
			return text
		}
		if text := strings.TrimSpace(message.TextContent); text != "" {
			return text
		}
	}
	return ""
}

// announceLiveBinding pushes a short host note into the voice conversation
// naming the new binding. liveSessionOptions already told the model the original
// session_id, so without this note it keeps naming the old session out loud.
// The new session's history is deliberately not re-snapshotted: that would
// rewrite the spoken transcript and burn tokens.
func (s *serveServer) announceLiveBinding(ctx context.Context, record *liveSession, target liveSwitchTarget) {
	provider := record.providerSessionRef()
	if provider == nil {
		return
	}
	label := "chat session " + target.SessionID
	if target.Number > 0 {
		label = fmt.Sprintf("chat session #%d (%s)", target.Number, target.SessionID)
	}
	if title := strings.TrimSpace(target.Title); title != "" {
		label += fmt.Sprintf(", %q", title)
	}
	note := "Host note: this voice call is now bound to " + label + ". The previously bound session is no longer driven by voice; speak about the new session from now on."
	// The rebind has already happened, so the note must not be cancelled by a
	// disconnecting client. It is still bounded, and the lifecycle lock is not
	// held across the provider write.
	noteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveBindingAnnounceTimeout)
	defer cancel()
	if err := provider.AppendText(noteCtx, note); err != nil {
		log.Printf("[live] session %s binding note: %v", record.id, err)
	}
}

func (s *serveServer) liveProvider() (live.Provider, error) {
	return s.serveLiveComponent.provider(s.liveConfig)
}

func (s *serveServer) watchLiveAudioAttachment(record *liveSession) {
	s.serveLiveComponent.watchLiveAudioAttachment(record, s.shutdownCh)
}

func (s *serveServer) watchLiveIdle(record *liveSession) {
	s.serveLiveComponent.watchLiveIdle(record, s.liveConfig().ResolvedIdleTimeout(), s.shutdownCh)
}
