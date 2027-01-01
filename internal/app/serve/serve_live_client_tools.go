package serve

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/liveclient"
	"github.com/term-llm/term-llm/internal/app/serve/liveprogress"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
)

// Page tools in server delegation mode.
//
// A web client whose page offers WebMCP tools passes them to its own chat turns
// as passthrough functions: a call ends the run, and the page runs the tool and
// continues the response with a function_call_output. A voice delegation is a
// turn the host starts, so on its own it has neither the schemas nor anyone to
// run a call. The client therefore declares its page tools for the call —
// client_tools on the start request, replaced later through /client_tools — and
// the host offers them to every delegated turn. When a delegated run stops on
// page calls, the host publishes live.tool_calls_requested, the client runs the
// calls and posts their outputs, and the host continues the turn with them
// itself. The delegation stays a host turn from start to finish, so it keeps its
// live context, steering, progress notes, and spoken answer.

const (
	// liveClientToolResultLimitBytes bounds one round of page tool outputs. The
	// web UI caps each output at 100k characters, and a round can answer many
	// parallel calls, which a typed turn could send in one /v1/responses body.
	liveClientToolResultLimitBytes = 16 << 20
	// liveClientToolRoundLimit bounds consecutive page tool rounds in one
	// delegation, as the web UI bounds them within one typed turn.
	liveClientToolRoundLimit = 8
	// liveClientToolInlineCallLimit bounds page tool calls one delegated run
	// makes inside an inline tool loop, where each call is its own round. A
	// passthrough round can batch several calls, so this allows more.
	liveClientToolInlineCallLimit = 4 * liveClientToolRoundLimit
	// liveClientToolRequestHistoryLimit bounds the answered rounds kept per call
	// for idempotent replay, like liveClientDelegationHistoryLimit.
	liveClientToolRequestHistoryLimit = 64
	// liveClientToolContinuationTimeout bounds starting the run that carries
	// accepted results, which a hang-up no longer cancels.
	liveClientToolContinuationTimeout = 30 * time.Second
)

// errLivePageToolsSuperseded reports page tool results that arrived after
// another turn took the conversation: the calls they answer were already dropped.
var errLivePageToolsSuperseded = errors.New("the conversation moved on before the device tools finished, so their results were not used")

// setClientTools replaces the page tools declared for this call.
func (l *liveSession) setClientTools(tools []json.RawMessage) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return errLiveCallEnded
	}
	l.clientToolGeneration++
	l.revokeClientToolLeasesLocked("client tool generation changed", -1)
	l.clientTools = tools
	l.lastActivity = time.Now()
	return nil
}

// declaredClientTools returns the page tools declared for this call.
func (l *liveSession) declaredClientTools() []json.RawMessage {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.clientTools)
}

// liveClientToolRequest is one round of page tool calls published to the client.
// Like liveClientDelegation it outlives its waiter, so a result the client
// retries is told "duplicate" rather than "unknown". Every field is read and
// written under liveSession.mu, and calls never changes after publication.
type liveClientToolRequest struct {
	lease      *core.ClientToolLease
	id         string
	sessionID  string
	responseID string
	deadline   time.Time
	calls      []liveclient.ToolCall
	done       chan struct{}
	// result is the accepted answer until its waiter takes it; digest keeps
	// identifying that answer afterwards, for replays.
	result    *liveclient.ToolResult
	digest    *[sha256.Size]byte
	abandoned bool
}

// abandonLocked releases the waiter without a result, because the call has ended.
func (e *liveClientToolRequest) abandonLocked() {
	if e.done == nil {
		return
	}
	e.abandoned = true
	close(e.done)
	e.done = nil
}

func (l *liveSession) beginClientToolRequestForContext(ctx context.Context, requestID, sessionID, responseID string, calls []liveclient.ToolCall, deadline ...time.Time) (<-chan struct{}, error) {
	expires := time.Now().Add(liveClientDelegationTimeout)
	if len(deadline) > 0 {
		expires = deadline[0]
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended {
		return nil, errLiveCallEnded
	}
	if err := core.BeginClientToolDispatch(ctx); err != nil {
		return nil, err
	}
	if l.clientToolRequestLocked(requestID) != nil {
		return nil, errors.New("this tool call request is already known to the device")
	}
	entry := &liveClientToolRequest{
		id: requestID, sessionID: sessionID, responseID: responseID, calls: calls, deadline: expires, done: make(chan struct{}), lease: core.ClientToolCallLease(ctx),
	}
	// A call runs one delegated turn at a time, so only the newest round can
	// have a waiter and dropping the oldest never strands one.
	l.clientToolRequests = append(l.clientToolRequests, entry)
	if len(l.clientToolRequests) > liveClientToolRequestHistoryLimit {
		l.clientToolRequests = l.clientToolRequests[1:]
	}
	l.publishClientToolRequestLocked(entry, false)
	return entry.done, nil
}

func (l *liveSession) clientToolRequestLocked(requestID string) *liveClientToolRequest {
	for _, entry := range l.clientToolRequests {
		if entry.id == requestID {
			return entry
		}
	}
	return nil
}

// publishClientToolRequestLocked emits one live.tool_calls_requested. resend
// marks a repeat, which a client that already ran the round answers again from
// its results instead of running any tool twice.
func (l *liveSession) publishClientToolRequestLocked(entry *liveClientToolRequest, resend bool) {
	if entry.lease != nil && entry.lease.Check() != nil {
		return
	}
	l.appendEventLocked(liveEventToolCallsRequested, map[string]any{
		"session_id": entry.sessionID, "request_id": entry.id, "response_id": entry.responseID,
		"calls": entry.calls, "resend": resend, "deadline_ms": entry.deadline.UnixMilli(), "foreground_only": entry.lease != nil,
	})
}

// resendClientToolRequest republishes a round still waiting for its results.
// The event ring is bounded, so one publication is not a guaranteed delivery.
func (l *liveSession) resendClientToolRequest(requestID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if entry := l.clientToolRequestLocked(requestID); entry != nil && entry.done != nil {
		l.publishClientToolRequestLocked(entry, true)
	}
}

// clientToolRequestCalls returns the calls a round asked for, which its result
// must answer.
func (l *liveSession) clientToolRequestCalls(requestID string) ([]liveclient.ToolCall, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.clientToolRequestLocked(requestID)
	if entry == nil {
		return nil, false
	}
	return entry.calls, true
}

// completeClientToolRequest resolves one posted result. As for delegations, the
// first writer wins, and the decision and the hand-off share one critical
// section; only the digest is computed outside it.
func (l *liveSession) completeClientToolRequest(requestID string, result liveclient.ToolResult) liveDelegationResultOutcome {
	digest := result.Digest()
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.clientToolRequestLocked(requestID)
	if entry == nil {
		return liveDelegationResultUnknown
	}
	outcome := liveDelegationResultConflict
	entry.lease.AcceptResult(func() {
		switch {
		case entry.digest != nil && *entry.digest == digest:
			outcome = liveDelegationResultDuplicate
		case entry.digest != nil, entry.done == nil:
			// Conflicting or retired result: never absorb a late device effect.
		default:
			accepted := result
			entry.result, entry.digest = &accepted, &digest
			close(entry.done)
			entry.done = nil
			outcome = liveDelegationResultAccepted
		}
	})
	if outcome == liveDelegationResultAccepted {
		l.lastActivity = time.Now()
	}
	return outcome
}

// finishClientToolRequest retires the waiter for requestID and reports how the
// round resolved, handing over the accepted result. The entry and the result's
// digest stay for idempotent replay.
func (l *liveSession) finishClientToolRequest(requestID string) (*liveclient.ToolResult, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.clientToolRequestLocked(requestID)
	if entry == nil {
		return nil, false
	}
	result := entry.result
	entry.done, entry.result = nil, nil
	return result, entry.abandoned
}

// cancelClientToolRequest tells a connected page to stop executing a timed-out
// or superseded round. The deadline on the request also fences reconnects that
// miss this event from starting further side effects after expiry.
func (l *liveSession) cancelClientToolRequest(requestID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.appendEventLocked(liveEventToolCallsCancelled, map[string]any{"request_id": requestID})
}

// liveClientToolsRequest replaces the page tools declared for a call.
type liveClientToolsRequest struct {
	Tools []json.RawMessage `json:"tools"`
}

// handleLiveClientTools replaces the page tools a server-mode call offers its
// delegated turns. A client keeps the declaration current as its page's tools,
// or the ones it allows in the bound conversation, change. A delegation already
// running keeps the tools it started with.
func (s *serveServer) handleLiveClientTools(w http.ResponseWriter, r *http.Request, liveID string) {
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
	if record.delegationMode == liveDelegationModeClient {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", `client_tools is only accepted with "delegation_mode":"server"`)
		return
	}
	var request liveClientToolsRequest
	if !liveclient.DecodeBody(w, r, liveclient.ToolsLimitBytes+liveTextLimitBytes, "the declared tools are too large", &request) {
		return
	}
	tools, err := liveclient.ToolDefinitions(request.Tools)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	if err := record.setClientTools(tools); err != nil {
		writeOpenAIError(w, http.StatusConflict, "conflict_error", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "tools": len(tools)})
}

// handleLiveToolCallsResult accepts the client's results for one round of page
// tool calls. The Live router enforces peer ownership; the request ID is
// correlation, not a capability. Replays follow the delegation
// result contract: an identical one is a duplicate, a different one a conflict.
func (s *serveServer) handleLiveToolCallsResult(w http.ResponseWriter, r *http.Request, liveID, requestID string) {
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
	requestID = strings.TrimSpace(requestID)
	calls, ok := record.clientToolRequestCalls(requestID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live tool call request not found")
		return
	}
	var request liveclient.ToolResultRequest
	if !liveclient.DecodeBody(w, r, liveClientToolResultLimitBytes, "the tool results are too large", &request) {
		return
	}
	result, err := liveclient.ValidateToolResult(request, calls)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	switch record.completeClientToolRequest(requestID, result) {
	case liveDelegationResultAccepted:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case liveDelegationResultDuplicate:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "duplicate": true})
	case liveDelegationResultConflict:
		writeOpenAIError(w, http.StatusConflict, "conflict_error", "this tool call request is no longer accepting that result")
	default:
		writeOpenAIError(w, http.StatusNotFound, "invalid_request_error", "live tool call request not found")
	}
}

// pageTools returns the page tools the call's client declared, if any.
func (d *serveLiveDelegator) pageTools() []json.RawMessage {
	if d.live == nil {
		return nil
	}
	return d.live.declaredClientTools()
}

// streamDelegation speaks a delegated run and, each time a run stops on page
// tool calls, has the client run them and speaks the run that continues with
// their results. One progress tracker spans every round, so the voice model
// hears one account of the work instead of a restart per run.
func (d *serveLiveDelegator) streamDelegation(ctx context.Context, sessionID string, run *responseRun, tools []json.RawMessage, emit func(live.DelegationChunk)) error {
	progress := liveprogress.New(emit, time.Now)
	names := liveclient.ToolNames(tools)
	for round := 0; ; round++ {
		if err := d.streamRunProgress(ctx, run, emit, progress); err != nil {
			return err
		}
		calls := pendingPageToolCalls(run, names)
		if len(calls) == 0 {
			return nil
		}
		if round == liveClientToolRoundLimit {
			return fmt.Errorf("stopped after %d rounds of device tool calls", liveClientToolRoundLimit)
		}
		results, err := d.runPageTools(ctx, sessionID, run, calls, progress)
		if err != nil {
			return err
		}
		if run, err = d.continueWithPageTools(ctx, sessionID, run, results, tools); err != nil {
			return err
		}
	}
}

// pendingPageToolCalls returns the declared page tool calls a completed run
// stopped on, in call order. Any other passthrough call is left unanswered, as
// the web UI leaves it, and the next turn drops it.
func pendingPageToolCalls(run *responseRun, names map[string]bool) []liveclient.ToolCall {
	if len(names) == 0 {
		return nil
	}
	run.mu.Lock()
	pending := run.pendingClientCalls
	run.mu.Unlock()
	var calls []liveclient.ToolCall
	for _, call := range pending {
		id, name := strings.TrimSpace(stringValue(call["call_id"])), stringValue(call["name"])
		if id == "" || !names[name] {
			continue
		}
		arguments := stringValue(call["arguments"])
		if strings.TrimSpace(arguments) == "" {
			arguments = "{}"
		}
		calls = append(calls, liveclient.ToolCall{CallID: id, Name: name, Arguments: arguments})
	}
	return calls
}

// runPageTools has the client run one round of page tool calls and returns the
// tool results that continue the turn. Progress shows the round as tools
// running on the user's device, so a slow device reads as work, not silence.
func (d *serveLiveDelegator) runPageTools(ctx context.Context, sessionID string, run *responseRun, calls []liveclient.ToolCall, progress *liveprogress.Progress) ([]core.Message, error) {
	var started time.Time
	published := func() {
		started = time.Now()
		observePageTools(progress, "response.tool_exec.start", calls, map[string]any{"started_at": started.UnixMilli()})
		progress.Tick()
	}
	outputs, err := d.pageToolRound(ctx, sessionID, run.id, calls, progress, published)
	// Only a round the client was asked to run is reported as having run.
	if !started.IsZero() {
		observePageTools(progress, "response.tool_exec.end", calls, map[string]any{
			"success": err == nil, "duration_ms": time.Since(started).Milliseconds(),
		})
	}
	if err != nil {
		return nil, err
	}
	messages := make([]core.Message, len(calls))
	for i, call := range calls {
		messages[i] = core.ToolResultMessage(call.CallID, call.Name, outputs[i], nil)
	}
	return messages, nil
}

// pageToolRound publishes one round of page tool calls and waits for the
// client's outputs, one per call in call order. progress may be nil when the
// run's own event stream already reports the round; published, if set, runs
// once the round has been published.
func (d *serveLiveDelegator) pageToolRound(ctx context.Context, sessionID, responseID string, calls []liveclient.ToolCall, progress *liveprogress.Progress, published func()) ([]string, error) {
	if d.live == nil {
		return nil, errors.New("the live call is unavailable")
	}
	requestID := "tools_" + randomSuffix()
	limit := d.toolTimeout
	if limit <= 0 {
		limit = liveClientDelegationTimeout
	}
	done, err := d.live.beginClientToolRequestForContext(ctx, requestID, sessionID, responseID, calls, time.Now().Add(limit))
	if err != nil {
		return nil, err
	}
	if published != nil {
		published()
	}
	waitErr := d.awaitPageTools(ctx, done, requestID, progress)
	result, abandoned := d.live.finishClientToolRequest(requestID)
	if result == nil && !abandoned {
		d.live.cancelClientToolRequest(requestID)
	}
	switch {
	case result != nil && result.Error != "":
		return nil, errors.New(result.Error)
	case result != nil && len(result.Outputs) == len(calls):
		return result.Outputs, nil
	case result != nil:
		return nil, errors.New("the device answered a different number of tool calls than it was asked")
	case abandoned:
		return nil, errors.New("the live call ended before the device ran its tools")
	case waitErr != nil:
		return nil, waitErr
	}
	// done only closes with a result or an abandonment recorded, so this is
	// unreachable — but continuing here would answer the calls with nothing.
	return nil, errors.New("the device tools ended without an answer")
}

// inlinePageTools answers page tool calls a provider makes inside its own tool
// loop. Such a provider (claude-bin and the other CLI bridges) blocks on the
// call instead of ending its turn on it, so the run never stops with the call
// pending for streamDelegation to hand over. Each call becomes its own round,
// run while the provider waits, and its output returns as the tool result. The
// run's events already report the call, so no progress is fed.
//
// Unlike a passthrough round, a device failure or timeout does not end the
// delegation: it becomes the call's tool error, which the model sees and can
// recover from inside the turn it is still running.
type inlinePageTools struct {
	d         *serveLiveDelegator
	runtime   *serveRuntime
	sessionID string
	names     map[string]bool
	// turn admits one device round at a time. Parallel bridge calls would
	// otherwise publish overlapping rounds that the page runs concurrently,
	// where a passthrough turn sends them as one batch the page runs in order.
	turn  chan struct{}
	calls atomic.Int32
}

// inlinePageToolRun is the runner for one run, which names the response its
// rounds continue.
type inlinePageToolRun struct {
	*inlinePageTools
	responseID string
	lease      *core.ClientToolLease
}

func (r inlinePageToolRun) ClientToolLease() *core.ClientToolLease { return r.lease }

// newClientToolLease admits only a unique, currently attached foreground event
// owner. Disconnect is terminal for this capability: a reconnect must not renew
// a surviving cell. Direct inline calls do not depend on this stricter contract.
func (l *liveSession) newClientToolLease(responseID, sessionID string, owner int, generation uint64, specs []core.ToolSpec) *core.ClientToolLease {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.ended || l.sessionID != sessionID || l.clientToolGeneration != generation || len(l.subscribers) != 1 {
		return nil
	}
	if _, attached := l.subscribers[owner]; !attached || l.subscriberDropped[owner] {
		return nil
	}
	return l.clientToolLeases.Admit(core.ClientToolBinding{
		ResponseID: responseID, SessionID: sessionID,
		ClientID: l.id, Generation: fmt.Sprintf("%s/%d/%d", l.id, owner, generation),
	}, specs, liveClientToolSpecs(l.clientTools), owner, liveClientToolRequestHistoryLimit)
}

// revokeClientToolLeasesLocked must be called synchronously under l.mu from
// unsubscribe/overflow (one owner), end and owner/session change (all owners).
func (l *liveSession) revokeClientToolLeasesLocked(reason string, owner int) {
	l.clientToolLeases.Revoke(reason, owner)
}

// ResponseClientToolsDone is also called at the actual response terminal
// boundary, not just when its request context expires or wait_script times out.
func (r inlinePageToolRun) ResponseClientToolsDone() {
	if r.inlinePageTools == nil || r.d == nil || r.d.live == nil {
		return
	}
	r.d.live.clientToolLeases.End(r.lease)
}

// inlinePageToolRunner returns the runner factory for one delegated run, or nil
// when no page tools are declared. The state it shares — the round gate and the
// call budget — spans every resume of the run.
func (d *serveLiveDelegator) inlinePageToolRunner(runtime *serveRuntime, sessionID string, tools []json.RawMessage) func(responseID string) core.ClientToolRunner {
	names := liveclient.ToolNames(tools)
	if len(names) == 0 {
		return nil
	}
	shared := &inlinePageTools{d: d, runtime: runtime, sessionID: sessionID, names: names, turn: make(chan struct{}, 1)}
	specs := liveClientToolSpecs(tools)
	var generation uint64
	owner := -1
	if d.live != nil {
		d.live.mu.Lock()
		generation = d.live.clientToolGeneration
		if len(d.live.subscribers) == 1 {
			for id := range d.live.subscribers {
				owner = id
			}
		}
		d.live.mu.Unlock()
	}
	return func(responseID string) core.ClientToolRunner {
		var lease *core.ClientToolLease
		if d.live != nil && len(specs) == len(names) {
			lease = d.live.newClientToolLease(responseID, sessionID, owner, generation, specs)
		}
		return inlinePageToolRun{inlinePageTools: shared, responseID: responseID, lease: lease}
	}
}

func liveClientToolSpecs(tools []json.RawMessage) []core.ToolSpec {
	return core.ParseClientFunctionTools(tools)
}

func (p *inlinePageTools) OwnsClientTool(name string) bool { return p.names[name] }

func (r inlinePageToolRun) RunClientTool(ctx context.Context, call core.ToolCall) (core.ToolOutput, error) {
	if r.calls.Add(1) > liveClientToolInlineCallLimit {
		return core.ToolOutput{}, fmt.Errorf("stopped after %d device tool calls", liveClientToolInlineCallLimit)
	}
	// The device's time is not the model's: like an approval wait, it does not
	// count against the run's response timeout.
	if r.runtime != nil {
		defer r.runtime.pauseForInteractiveWait()()
	}
	select {
	case r.turn <- struct{}{}:
		defer func() { <-r.turn }()
	case <-ctx.Done():
		return core.ToolOutput{}, ctx.Err()
	}
	arguments := string(call.Arguments)
	if strings.TrimSpace(arguments) == "" {
		arguments = "{}"
	}
	calls := []liveclient.ToolCall{{CallID: call.ID, Name: call.Name, Arguments: arguments}}
	outputs, err := r.d.pageToolRound(ctx, r.sessionID, r.responseID, calls, nil, nil)
	if err != nil {
		return core.ToolOutput{}, err
	}
	return core.TextOutput(outputs[0]), nil
}

// observePageTools feeds progress the tool events a round would have had if the
// engine had run it, so status notes name the tools the device is running.
func observePageTools(progress *liveprogress.Progress, event string, calls []liveclient.ToolCall, fields map[string]any) {
	for _, call := range calls {
		payload := map[string]any{"call_id": call.CallID, "tool_name": call.Name, "tool_info": "on the user's device"}
		for key, value := range fields {
			payload[key] = value
		}
		if data, err := json.Marshal(payload); err == nil {
			progress.Observe(event, data)
		}
	}
}

// awaitPageTools blocks until the round resolves, republishing the request and
// ticking progress meanwhile, and reports why the wait ended when it was not the
// client answering.
func (d *serveLiveDelegator) awaitPageTools(ctx context.Context, done <-chan struct{}, requestID string, progress *liveprogress.Progress) error {
	interval, limit := d.toolResendInterval, d.toolTimeout
	if interval <= 0 {
		interval = liveClientDelegationResendInterval
	}
	if limit <= 0 {
		limit = liveClientDelegationTimeout
	}
	var tick func()
	if progress != nil {
		tick = progress.Tick
	}
	return (core.ClientToolWait{
		Timeout: limit, ResendInterval: interval, TickInterval: liveprogress.TickInterval,
		Resend: func() { d.live.resendClientToolRequest(requestID) }, Tick: tick,
	}).Await(ctx, done)
}

// continueWithPageTools starts the run that carries a round's results back to
// the model, once the run that stopped on the calls has settled. It refuses when
// another turn took the session meanwhile, because the results would then answer
// calls that turn has already dropped.
//
// The call may already be over: starting playback on a phone hangs up as soon as
// the result is accepted. The run starts regardless, so the conversation records
// what the device did, but without page tools, which nobody is left to run.
func (d *serveLiveDelegator) continueWithPageTools(ctx context.Context, sessionID string, stopped *responseRun, results []core.Message, tools []json.RawMessage) (*responseRun, error) {
	call := ctx
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), liveClientToolContinuationTimeout)
	defer cancel()
	if stopped.settled != nil {
		select {
		case <-stopped.settled:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	runtime, _, err := d.server.linkedRuntimeForRequest(linkedLiveContext(ctx, d.live), sessionID)
	if errors.Is(err, errServeSessionBusy) {
		return nil, errLivePageToolsSuperseded
	}
	if err != nil {
		return nil, err
	}
	stopped.mu.Lock()
	stoppedID := stopped.continuationResponseID
	stopped.mu.Unlock()
	previous := d.previousResponseID(ctx, runtime, sessionID)
	if stoppedID != "" && previous != "" && previous != stoppedID {
		return nil, errLivePageToolsSuperseded
	}
	if call.Err() != nil {
		tools = nil
	}
	run, err := d.startDelegatedRun(runtime, sessionID, previous, results, tools, previous)
	if errors.Is(err, errServeSessionBusy) {
		return nil, errLivePageToolsSuperseded
	}
	return run, err
}

func (l *liveSession) clientToolEventDeliverable(event liveSessionEvent) bool {
	if event.Type != liveEventToolCallsRequested || event.Data["foreground_only"] != true {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.clientToolRequestLocked(stringValue(event.Data["request_id"]))
	return entry != nil && entry.lease != nil && entry.lease.Check() == nil
}
