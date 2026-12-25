package livecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/tools"
)

const (
	// MaxTurns bounds the router's agentic turns, each of which is one
	// provider request and one tool round.
	//
	// Eight, because four was measured to be too few. A model that cannot find the
	// session on its first guess broadens the query and searches again — observed
	// live as three `session_directory` calls for "switching back to the session
	// where I was managing session with voice" — and with a budget of four the turn
	// ended with the searches done and no sentence left to say. The realistic worst
	// case is a few widening lookups, one change, and the spoken answer, so the cap
	// has to sit above that rather than exactly on it. Wall-clock is bounded by
	// TurnTimeout regardless, and a workspace request hands off on its
	// first turn, so this budget only ever applies to session management.
	MaxTurns = 8
	// TurnTimeout bounds one routing turn. It is a ceiling on how long the
	// voice model waits for its own answer, so it sits just above the slowest
	// tolerable silence rather than at the providers' own limits; a turn that runs
	// longer is a failure the controller falls open on rather than an unbounded wait.
	TurnTimeout = 30 * time.Second
	// liveControlAnswerLimitBytes bounds the answer the router speaks back. The
	// transport appends to the voice model in live.MaxAppendBytes (500-byte) chunks,
	// so an answer longer than this arrives split across appends for no gain: the
	// router is asked for one or two spoken sentences, and anything past a few
	// hundred bytes is it transcribing tool output.
	liveControlAnswerLimitBytes = 400
	// liveControlTranscriptLimitBytes bounds the recent conversation the router reads.
	// It exists so a reference like "the attachment icons one" can be resolved to a
	// session that was just read out, and four kilobytes of speech is far more than
	// one such reference needs.
	liveControlTranscriptLimitBytes = 4 << 10
	// PassToWorkspaceToolName is the host-local tool the router calls to hand a
	// request to the workspace agent. It has no schema in any registry and no
	// authority context: it exists only inside one routing turn's engine, and it
	// writes to that turn's recorder, so a model cannot reach it from anywhere else.
	PassToWorkspaceToolName = "pass_to_workspace"
)

// SystemPrompt is deliberately static, so providers can cache it: every
// request travels in the user message, including the current binding.
//
// Almost every delegation is workspace work, so the prompt says so first and asks
// for it to be handed over immediately: the router's cost is a model turn in front
// of every request, and the only thing that makes that affordable is that the common
// path calls one tool and stops.
const SystemPrompt = `You triage one spoken request for a term-llm voice call.

You can do two things:
1. Manage the call itself — list or search the user's chat sessions, start a new conversation, move this call to a different session, inspect or change its voice, or check, list, or switch this session's chat model — using the call-control tools.
2. Hand everything else to the workspace agent with pass_to_workspace.

Almost every request is workspace work: code, files, the shell, investigation, questions about the project, including coding or discussion about AI models or model switching. Hand those over immediately, without calling any other tool.

Handle it yourself only when the request is about the user's sessions, this call, its voice, or this session's chat model — however it is phrased, including pointing at a session or model that was just listed ("the attachment icons one", "the second one", "that one", "go back to the previous one"), asking which model is active, or asking for a new session ("start a new conversation in the term-llm project"). live_switch_session needs a session number or a full session id from a session_directory result, so look it up first and never invent one; live_new_session takes an optional project and agent and starts an empty conversation. Use list_models to check the current model or search available models without changing anything; when only asked which model is active, name only the current model. Call switch_model only on an explicit request to change or reset the model (at most once per turn): send the target as spoken (e.g. "Astra", or "auto") — never invent a provider prefix or list first unless resolving an ordinal/reference from the recent conversation. If switch_model returns ambiguous, not_found, or unavailable, stop and report it without guessing or retrying, and never claim a switch unless status is "switched".

When you hand over, pass the request through unchanged unless speech recognition garbled it or it is padded with filler; then pass a cleaned-up version that keeps the user's meaning and every detail. Never answer a workspace request yourself.

When you handle it yourself, answer in one or two short sentences that will be read aloud, naming the session or model you acted on.`

const liveSwitchResolverSystemPrompt = `You resolve one spoken request to move a term-llm voice call to an existing chat session.

You have exactly two tools. Use session_directory to find candidate sessions, then call live_switch_session only with a session number or full session id returned by the directory. Never invent a target. You cannot start sessions, change voice settings, hand work to another agent, or answer unrelated requests.

If one target is clear, switch and briefly confirm it by name. If there is no unique match, ask one short "which one?" question naming the best candidates. Do not claim a switch unless live_switch_session succeeded.`

// Host supplies call-scoped control authority and model selection. It never
// exposes chat runtimes, response runs, or their synchronization primitives.
type Host interface {
	ControlProvider(context.Context, string) (core.Provider, error)
	ControlAuthority(context.Context, string) context.Context
	ModelAuthority(context.Context, string) context.Context
	ControlBindingLabel(context.Context, string) string
}

// Executor runs ephemeral routing turns using the authority of one live call.
type Executor struct{ host Host }

// NewExecutor binds routing turns to the host of one live call.
func NewExecutor(host Host) *Executor { return &Executor{host: host} }

// Run runs one routing turn. There is no runtime, no checkpoint, and no
// session state: the control tools act through the host's own context, the handoff
// tool writes to this turn's recorder, and the answer exists only to be spoken back
// to the voice model.
func (e *Executor) Run(ctx context.Context, sessionID string, request live.RouteRequest) (live.RouteResult, error) {
	provider, err := e.host.ControlProvider(ctx, sessionID)
	if err != nil || provider == nil {
		// An unreachable router is not a failed run: the request may be ordinary
		// work, and the controller's answer to a router error is to run it in the
		// session lane. The cause stays in the operator log.
		if err == nil {
			err = errors.New("no fast model is configured")
		}
		log.Printf("[serve] live router unavailable for %s: %v", sessionID, err)
		return live.RouteResult{}, fmt.Errorf("live router unavailable: %w", err)
	}

	turnCtx, cancel := context.WithTimeout(e.host.ControlAuthority(ctx, sessionID), TurnTimeout)
	defer cancel()
	// The recorder holds the turn's cancel func so the handoff tool can end the turn
	// from inside itself. It is built after the context so the func is never mutated
	// while the turn runs.
	handoff := &workspaceHandoff{cancel: cancel}
	acted := &controlActivity{}
	engine, specs := newLiveControlEngine(provider, handoff, acted)

	// Ephemeral plus a consistent session id keeps the turn out of every session's
	// provider-side state; DisableExternalWebFetch and the zero search flags keep it
	// from acquiring capabilities this lane never grants. Unlike a side question, the
	// router is expected to call tools, so the tool surface and the turn budget stay
	// populated.
	llmRequest := core.Request{
		Messages: []core.Message{
			core.SystemText(SystemPrompt),
			core.UserText(e.userMessage(ctx, sessionID, request)),
		},
		Ephemeral:               true,
		SessionID:               sessionID,
		Tools:                   specs,
		MaxTurns:                MaxTurns,
		DisableExternalWebFetch: true,
	}
	// The tools are call-scoped: without this context each control tool denies, so
	// the turn must run under the authority the host builds and never the caller's.
	stream, err := engine.Stream(turnCtx, llmRequest)
	if err != nil {
		return live.RouteResult{}, fmt.Errorf("live router: %w", err)
	}
	defer stream.Close()

	var answer strings.Builder
	for {
		event, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			// The common path is workspace work, and pass_to_workspace cancels the
			// turn from inside its own Execute, so the cancellation arrives here as an
			// error: paying for another provider round trip to collect a final sentence
			// nobody reads would put a whole model turn of voice latency in front of
			// every work request. A recorded handoff is therefore read as the decision
			// without waiting for the stream to end — unless the turn also ran a control
			// tool, which is the evidence that outranks it (see liveRouteResult).
			return liveRouteResult(handoff, acted, "", fmt.Errorf("live router turn: %w", err))
		}
		if event.Type == core.EventTextDelta {
			answer.WriteString(event.Text)
		}
		if event.Type == core.EventError && event.Err != nil {
			return liveRouteResult(handoff, acted, "", fmt.Errorf("live router turn: %w", event.Err))
		}
	}
	return liveRouteResult(handoff, acted, liveControlClipAnswer(strings.TrimSpace(answer.String())), nil)
}

// SwitchOutcomeKind identifies the evidence left by a restricted switch turn.
type SwitchOutcomeKind string

const (
	SwitchSucceeded SwitchOutcomeKind = "switched"
	SwitchRefused   SwitchOutcomeKind = "refused"
	SwitchAmbiguous SwitchOutcomeKind = "ambiguous"
	SwitchFailOpen  SwitchOutcomeKind = "fail_open"
	SwitchError     SwitchOutcomeKind = "provider_error"
)

// SwitchOutcome contains the switch evidence and the answer to speak.
type SwitchOutcome struct {
	Kind   SwitchOutcomeKind
	Answer string
}

// ResolveSwitch runs the restricted second-stage agent used only after the
// classifier has confidently selected switch_session. Its evidence, not prose,
// determines the outcome.
func (e *Executor) ResolveSwitch(ctx context.Context, sessionID string, request live.RouteRequest) (SwitchOutcome, error) {
	activity := &liveSwitchResolverActivity{}
	_, err := e.runResolverTurn(ctx, sessionID, request, "live switch resolver", liveSwitchResolverSystemPrompt, e.host.ControlAuthority, func(context.CancelFunc) []core.Tool {
		return []core.Tool{
			&liveSwitchResolverTool{Tool: &tools.SessionDirectoryTool{}, activity: activity},
			&liveSwitchResolverTool{Tool: &tools.LiveSwitchSessionTool{}, activity: activity},
		}
	})
	outcome := activity.outcome()
	if err != nil {
		if outcome.Kind != SwitchFailOpen {
			return outcome, nil
		}
		return SwitchOutcome{Kind: SwitchError}, err
	}
	return outcome, nil
}

func (e *Executor) runResolverTurn(
	ctx context.Context,
	sessionID string,
	request live.RouteRequest,
	label, systemPrompt string,
	authority func(context.Context, string) context.Context,
	buildTools func(context.CancelFunc) []core.Tool,
) (string, error) {
	provider, err := e.host.ControlProvider(ctx, sessionID)
	if err != nil || provider == nil {
		if err == nil {
			err = fmt.Errorf("no %s model is configured", label)
		}
		return "", fmt.Errorf("%s unavailable: %w", label, err)
	}
	turnCtx, cancel := context.WithTimeout(authority(ctx, sessionID), TurnTimeout)
	defer cancel()
	eng, specs := newLiveToolEngine(provider, buildTools(cancel))
	stream, err := eng.Stream(turnCtx, core.Request{
		Messages: []core.Message{
			core.SystemText(systemPrompt),
			core.UserText(e.userMessage(ctx, sessionID, request)),
		},
		Ephemeral: true, SessionID: sessionID, Tools: specs,
		MaxTurns: MaxTurns, DisableExternalWebFetch: true,
	})
	if err != nil {
		return "", fmt.Errorf("%s: %w", label, err)
	}
	defer stream.Close()
	var text strings.Builder
	for {
		event, recvErr := stream.Recv()
		if errors.Is(recvErr, io.EOF) {
			return liveControlClipAnswer(strings.TrimSpace(text.String())), nil
		}
		if recvErr != nil {
			return "", fmt.Errorf("%s turn: %w", label, recvErr)
		}
		if event.Type == core.EventTextDelta {
			text.WriteString(event.Text)
		}
		if event.Type == core.EventError && event.Err != nil {
			return "", fmt.Errorf("%s turn: %w", label, event.Err)
		}
	}
}

type liveSwitchResolverActivity struct {
	mu              sync.Mutex
	switchOutput    string
	switchRefusal   error
	directoryOutput string
}

type liveSwitchResolverTool struct {
	core.Tool
	activity *liveSwitchResolverActivity
}

func (t *liveSwitchResolverTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	output, err := t.Tool.Execute(ctx, args)
	t.activity.mu.Lock()
	defer t.activity.mu.Unlock()
	switch t.Tool.Spec().Name {
	case tools.LiveSwitchSessionToolName:
		if err == nil {
			t.activity.switchOutput = output.Content
		} else if !controlAttemptRejected(err) {
			t.activity.switchRefusal = err
		}
	case tools.SessionDirectoryToolName:
		if err == nil {
			t.activity.directoryOutput = output.Content
		}
	}
	return output, err
}

func (a *liveSwitchResolverActivity) outcome() SwitchOutcome {
	if a == nil {
		return SwitchOutcome{Kind: SwitchFailOpen}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.switchOutput != "" {
		return SwitchOutcome{Kind: SwitchSucceeded, Answer: liveSwitchSuccessAnswer(a.switchOutput)}
	}
	if a.switchRefusal != nil {
		return SwitchOutcome{Kind: SwitchRefused, Answer: liveSwitchRefusalAnswer(a.switchRefusal)}
	}
	if a.directoryOutput != "" {
		return SwitchOutcome{Kind: SwitchAmbiguous, Answer: liveSwitchCandidatesAnswer(a.directoryOutput)}
	}
	return SwitchOutcome{Kind: SwitchFailOpen}
}

func liveSwitchSuccessAnswer(output string) string {
	var result struct {
		SessionID string `json:"session_id"`
		Number    int64  `json:"session_number"`
		Title     string `json:"title"`
	}
	if json.Unmarshal([]byte(output), &result) != nil {
		return "The call was switched to the requested session."
	}
	label := strings.TrimSpace(result.Title)
	if result.Number > 0 && label != "" {
		return fmt.Sprintf("Switched the call to session #%d, %s.", result.Number, label)
	}
	if label != "" {
		return "Switched the call to " + label + "."
	}
	if result.Number > 0 {
		return fmt.Sprintf("Switched the call to session #%d.", result.Number)
	}
	return "The call was switched to the requested session."
}

func liveSwitchRefusalAnswer(err error) string {
	return liveControlClipAnswer("I couldn't switch the call: " + strings.TrimSpace(err.Error()) + ".")
}

func liveSwitchCandidatesAnswer(output string) string {
	var result struct {
		Sessions []struct {
			Number int64  `json:"number"`
			Title  string `json:"title"`
		} `json:"sessions"`
	}
	if json.Unmarshal([]byte(output), &result) != nil || len(result.Sessions) == 0 {
		return "Which session did you mean? I couldn't find a clear match."
	}
	labels := make([]string, 0, min(4, len(result.Sessions)))
	for _, candidate := range result.Sessions[:min(4, len(result.Sessions))] {
		label := strings.TrimSpace(candidate.Title)
		if candidate.Number > 0 && label != "" {
			label = fmt.Sprintf("#%d %s", candidate.Number, label)
		} else if candidate.Number > 0 {
			label = fmt.Sprintf("#%d", candidate.Number)
		}
		if label != "" {
			labels = append(labels, label)
		}
	}
	if len(labels) == 0 {
		return "Which session did you mean?"
	}
	return liveControlClipAnswer("Which one did you mean: " + strings.Join(labels, ", ") + "?")
}

// liveRouteResult turns a finished turn into a decision. The two things a turn can
// leave behind are evidence and a handoff, and evidence is checked first.
//
// A control tool that ran settles the question: the request was session management,
// so it must never reach the session lane, whatever the turn did next. That includes
// the turn that reaches for a session tool and then hands the same request to the
// workspace agent anyway ("switch to the reflow one" passed through
// pass_to_workspace): the handoff asks for the one thing this lane exists to prevent
// — the control text becoming a chat turn in the bound session's transcript — and a
// switch would additionally be performed and never spoken about. The accepted cost
// of that precedence is a mixed request ("list my sessions and also fix the parser")
// losing its work half.
//
// A turn that neither acted nor handed anything over has produced no verdict at all.
// An answer with no tool call behind it proves nothing, and an empty one is a
// failure rather than a silent success: the request goes to the session lane with its
// original text, because swallowing a workspace request and speaking an improvised
// reply in its place is the worse of the two mistakes.
func liveRouteResult(handoff *workspaceHandoff, acted *controlActivity, answer string, err error) (live.RouteResult, error) {
	if acted.did() {
		if acted != nil && !acted.nonModelActed.Load() {
			if failed, ok := acted.models.unswitchedSwitchOutcome(); ok {
				return live.RouteResult{Handled: true, Answer: failed.Answer}, nil
			}
		}
		if answer != "" {
			return live.RouteResult{Handled: true, Answer: answer}, nil
		}
		if acted != nil && !acted.nonModelActed.Load() {
			if outcome := acted.models.outcome(""); outcome.Kind != ModelFailOpen && outcome.Answer != "" {
				return live.RouteResult{Handled: true, Answer: outcome.Answer}, nil
			}
		}
		if err == nil {
			err = errors.New("the session assistant acted but did not report what it did")
		}
		return live.RouteResult{}, live.FailControl(err)
	}
	if recorded := handoff.recorded(); recorded != "" {
		return live.RouteResult{Input: recorded}, nil
	}
	if err != nil {
		return live.RouteResult{}, err
	}
	return live.RouteResult{}, nil
}

// workspaceHandoff is the per-request recorder behind pass_to_workspace. It exists
// so the handoff survives the turn that made it — the turn is cancelled the moment
// the request is recorded — and so nothing else in the turn can observe or alter it.
type workspaceHandoff struct {
	cancel context.CancelFunc

	mu      sync.Mutex
	request string
}

// record stores the request for the workspace agent and ends the turn that produced
// it. Cancelling here rather than letting the model send a closing remark is what
// keeps the handoff to a single provider request; the router's own turn has nothing
// left to say that anyone will read.
func (h *workspaceHandoff) record(request string) {
	h.mu.Lock()
	h.request = strings.TrimSpace(request)
	h.mu.Unlock()
	if h.cancel != nil {
		h.cancel()
	}
}

func (h *workspaceHandoff) recorded() string {
	if h == nil {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.request
}

// passToWorkspaceTool hands one request to the workspace agent. It is host-local: it
// is not in any tool registry, needs no authority context, and writes to the
// recorder of the single routing turn that built it.
type passToWorkspaceTool struct {
	handoff *workspaceHandoff
}

// IsFinishingTool marks the handoff as the end of the turn. The cancellation in
// record is the primary stop, and this is the one that holds for providers whose
// tool loop runs outside the turn's context: either way the routing turn ends after
// this call instead of paying for a second provider request.
func (*passToWorkspaceTool) IsFinishingTool() bool { return true }

func (*passToWorkspaceTool) Spec() core.ToolSpec {
	return core.ToolSpec{
		Name: PassToWorkspaceToolName,
		Description: "Hand this request to the workspace agent, which has the files, shell, and project context. Use it for everything that is not " +
			"about the user's sessions, this call, its voice, or this session's chat model. Pass the user's request through unchanged, or cleaned up when speech recognition " +
			"garbled it or it is padded with filler.",
		Schema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"request": map[string]any{
					"type":        "string",
					"description": "The request for the workspace agent, keeping the user's meaning and every detail.",
				},
			},
			"required":             []any{"request"},
			"additionalProperties": false,
		},
	}
}

func (t *passToWorkspaceTool) Execute(_ context.Context, args json.RawMessage) (core.ToolOutput, error) {
	params := struct {
		Request string `json:"request"`
	}{}
	decoder := json.NewDecoder(bytes.NewReader(args))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&params); err != nil {
		return core.ToolOutput{}, tools.NewToolErrorf(tools.ErrInvalidParams, "invalid handoff: %v", err)
	}
	if strings.TrimSpace(params.Request) == "" {
		return core.ToolOutput{}, tools.NewToolError(tools.ErrInvalidParams, "a request for the workspace agent is required")
	}
	t.handoff.record(params.Request)
	return core.TextOutput("Handed to the workspace agent."), nil
}

func (*passToWorkspaceTool) Preview(args json.RawMessage) string {
	params := struct {
		Request string `json:"request"`
	}{}
	if err := json.Unmarshal(args, &params); err != nil || strings.TrimSpace(params.Request) == "" {
		return "Hand the request to the workspace agent"
	}
	return "Hand to the workspace agent: " + liveControlPreviewText(strings.TrimSpace(params.Request))
}

// liveControlPreviewText shortens a handoff request for the one-line tool preview
// the host UI and the voice commentary read. It cuts on a rune boundary for the same
// reason every other bound here does: a half rune is not text.
func liveControlPreviewText(text string) string {
	const limit = 60
	if len(text) <= limit {
		return text
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut]) + "…"
}

// liveControlScopedTools are the call-scoped tools: they act on the call, the
// user's sessions, and the current session's model, and each one requires the
// host-built authority context, so a schema in a registry grants nothing.
func liveControlScopedTools() []core.Tool {
	return []core.Tool{
		&tools.SessionDirectoryTool{},
		&tools.LiveSwitchSessionTool{},
		&ListModelsTool{},
		&SwitchModelTool{},
		&tools.LiveNewSessionTool{},
		&tools.LiveSettingsTool{},
	}
}

// liveControlTools is the whole surface one routing turn can reach: the
// call-scoped control tools and the host-local handoff. Registration grants
// nothing on its own — each control tool still requires the host-built context —
// and no other tool is registered or allowed.
func liveControlTools(handoff *workspaceHandoff, acted *controlActivity) []core.Tool {
	scoped := liveControlScopedTools()
	registered := make([]core.Tool, 0, len(scoped)+1)
	for _, tool := range scoped {
		registered = append(registered, &controlActivityTool{Tool: tool, acted: acted})
	}
	return append(registered, &passToWorkspaceTool{handoff: handoff})
}

// controlActivity records whether the router reached for a control tool. It is
// the evidence the outcome is decided on: a control tool that ran proves the
// request was call/session/model management, which is a fact about what happened
// rather than a reading of what the model wrote afterwards.
type controlActivity struct {
	acted         atomic.Bool
	nonModelActed atomic.Bool
	models        liveModelResolverActivity
}

func (a *controlActivity) did() bool { return a != nil && a.acted.Load() }

// controlActivityTool records how the turn acted and then runs the real tool
// unchanged.
//
// A recorded attempt means the model made a control request the host could act on,
// so the outcome is decided on it. That is true of every result the tool returns —
// a switch refused because the target already hosts another call is still a
// session-management request, and reporting that refusal to the voice model is right
// where re-running the request as workspace work would not be.
//
// It is not true of an attempt that never formed a valid request. Every one of these
// tools decodes with DisallowUnknownFields, so a single hallucinated argument key
// returns ErrInvalidParams; treating that as evidence would turn a workspace request
// into a control failure that never falls open, and the user's work would be lost.
// The same holds for ErrPermissionDenied, which means the host never granted the
// tool at all rather than that the model asked for something. Those two are the
// model failing to make a request; everything else, including every domain error,
// is the model having made one.
type controlActivityTool struct {
	core.Tool
	acted *controlActivity
}

func (t *controlActivityTool) Execute(ctx context.Context, args json.RawMessage) (core.ToolOutput, error) {
	name := t.Tool.Spec().Name
	if name == SwitchModelToolName && !t.acted.models.switchStarted.CompareAndSwap(false, true) {
		if _, err := liveModelAuthority(ctx); err != nil {
			return core.ToolOutput{}, err
		}
		return core.ToolOutput{}, errors.New("only one switch_model attempt is allowed per turn")
	}
	output, err := t.Tool.Execute(ctx, args)
	if !controlAttemptRejected(err) {
		t.acted.acted.Store(true)
		if name == ListModelsToolName || name == SwitchModelToolName {
			t.acted.models.record(name, output, err)
		} else {
			t.acted.nonModelActed.Store(true)
		}
	}
	return output, err
}

// controlAttemptRejected reports whether an error means the model did not manage to
// make a control request, as opposed to making one the host declined or could not
// carry out.
func controlAttemptRejected(err error) bool {
	var toolErr *tools.ToolError
	if !errors.As(err, &toolErr) {
		return false
	}
	return toolErr.Type == tools.ErrInvalidParams || toolErr.Type == tools.ErrPermissionDenied
}

// newLiveControlEngine builds the general router's throwaway engine. The engine
// helper takes the complete tool set explicitly so registration, request schemas,
// and the allowlist can never drift apart.
func newLiveControlEngine(provider core.Provider, handoff *workspaceHandoff, acted *controlActivity) (*engine.Engine, []core.ToolSpec) {
	return newLiveToolEngine(provider, liveControlTools(handoff, acted))
}

func newLiveToolEngine(provider core.Provider, registered []core.Tool) (*engine.Engine, []core.ToolSpec) {
	engine := engine.NewEngine(provider, nil)
	specs := make([]core.ToolSpec, 0, len(registered))
	allowed := make([]string, 0, len(registered))
	for _, tool := range registered {
		engine.RegisterTool(tool)
		spec := tool.Spec()
		specs = append(specs, spec)
		allowed = append(allowed, spec.Name)
	}
	engine.SetAllowedToolsFilter(allowed)
	return engine, specs
}

// liveControlUserMessage frames one request with the state the router needs to
// answer "which session is this?" and to tell a real switch from a no-op, which is
// exactly the per-request state the static system prompt must not carry. The recent
// conversation is included because the user points at things they just heard ("the
// attachment icons one") far more often than they name them.
func (e *Executor) userMessage(ctx context.Context, sessionID string, request live.RouteRequest) string {
	var b strings.Builder
	b.WriteString("Request: ")
	b.WriteString(strings.TrimSpace(request.Input))
	if delta := strings.TrimSpace(request.TranscriptDelta); delta != "" {
		b.WriteString("\nRecent conversation:\n")
		b.WriteString(liveControlTranscriptTail(delta))
	}
	b.WriteString("\nCurrent call binding: ")
	b.WriteString(e.host.ControlBindingLabel(ctx, sessionID))
	b.WriteString(".")
	return b.String()
}

// liveControlTranscriptTail keeps the most recent end of a transcript delta on a
// rune boundary. The recent end is the part a reference points back to.
func liveControlTranscriptTail(delta string) string {
	if len(delta) <= liveControlTranscriptLimitBytes {
		return delta
	}
	cut := len(delta) - liveControlTranscriptLimitBytes
	for cut < len(delta) && !utf8.RuneStart(delta[cut]) {
		cut++
	}
	return "…" + delta[cut:]
}

// liveControlClipAnswer shortens an over-long answer on a rune boundary. The
// ellipsis matters: a truncated answer that reads as complete would have the voice
// model recite an unfinished sentence.
func liveControlClipAnswer(text string) string {
	if len(text) <= liveControlAnswerLimitBytes {
		return text
	}
	cut := liveControlAnswerLimitBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimSpace(text[:cut]) + "…"
}

// NewEngine builds the same restricted tool surface used by control turns. The
// tools still require host-built context; constructing an engine grants no authority.
func NewEngine(provider core.Provider, cancel context.CancelFunc) (*engine.Engine, []core.ToolSpec) {
	return newLiveControlEngine(provider, &workspaceHandoff{cancel: cancel}, &controlActivity{})
}
