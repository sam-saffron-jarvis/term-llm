package serve

import (
	"context"
	"errors"
	"fmt"
	"strings"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/modelpolicy"
	"github.com/term-llm/term-llm/internal/tools"
)

// serveLiveControlExecutor triages the live call's delegations: one fast-model turn
// per delegation, with no chat session, no transcript write, and no persisted run.
// It is the host's live.Router.
type serveLiveControlExecutor struct {
	server *serveServer
	live   *liveSession
}

// Route decides what happens to one delegation. Every failure it returns is a
// failure the controller falls open on: the request still reaches the session lane,
// with its original text, so an unusable router costs nothing but a slower answer.
// Nothing here refuses a request, because the user made it either way.
func (e *serveLiveControlExecutor) Route(ctx context.Context, request live.RouteRequest) (live.RouteResult, error) {
	if e == nil || e.server == nil || e.live == nil {
		return live.RouteResult{}, errors.New("the live router is unavailable")
	}
	// Routing is traffic like any other: without this an all-control call is reaped
	// as idle while the user is still talking to it.
	e.live.touch()
	sessionID := e.live.boundSession()
	if sessionID == "" {
		return live.RouteResult{}, errors.New("the live call is not bound to a chat session")
	}
	return e.server.runLiveRoute(ctx, e.live, sessionID, request)
}

// newLiveControlProvider resolves the fast model behind the router. It follows the
// automatic-title convention rather than adding configuration: the bound session's
// own durable provider first, the configured default second, and the injectable
// factory for tests.
func (s *serveServer) newLiveControlProvider(ctx context.Context, sessionID string) (core.Provider, error) {
	providerKey, _ := s.persistedRuntimeIdentity(ctx, sessionID)
	defaultProvider := ""
	if s.cfgRef != nil {
		defaultProvider = s.cfgRef.DefaultProvider
	}
	var policy modelpolicy.Policy
	main := appruntime.ModelSelection{Provider: providerKey}
	if s.sessionMgr != nil {
		if rt, ok := s.sessionMgr.Get(sessionID); ok {
			policy = rt.modelPolicy
			main = appruntime.ModelSelection{Provider: rt.providerKey, Model: rt.defaultModel}
			providerKey = rt.providerKey
		}
	}
	if main.Model == "" && s.store != nil && sessionID != "" {
		sess, err := s.store.Get(ctx, sessionID)
		if err != nil {
			return nil, fmt.Errorf("load live control session: %w", err)
		}
		if sess == nil {
			return nil, fmt.Errorf("live control session %q is unavailable", sessionID)
		}
		policy, err = s.sessionModelPolicy(sess)
		if err != nil {
			return nil, err
		}
		main = appruntime.ModelSelection{Provider: appruntime.ResolveSessionProviderKey(s.cfgRef, sess), Model: sess.Model}
		providerKey = main.Provider
	}
	if s.liveControlProviderFactory != nil && !policy.Restricted() {
		return s.liveControlProviderFactory(providerKey)
	}
	provider, model, useFast := liveControlTarget(s.liveConfig(), providerKey, defaultProvider)
	if useFast {
		if !policy.Restricted() {
			return s.fastProvider(providerKey)
		}
		return appruntime.AuxProviderForPolicy(s.cfgRef, policy, main, providerKey, defaultProvider)
	}
	if policy.Restricted() {
		if err := policy.CheckWithConfig(s.cfgRef, "auxiliary", provider, model); err != nil {
			return appruntime.MainProviderForPolicy(s.cfgRef, policy, main)
		}
	}
	chosen, err := llm.NewProviderByName(s.cfgRef, provider, model)
	if err != nil {
		return nil, fmt.Errorf("live control provider %q: %w", provider, err)
	}
	return chosen, nil
}

// liveControlBindingLabel names the session the call drives right now. It degrades
// to the raw id and then to "unknown session" rather than failing: an unreadable
// store must not turn a spoken switch into an error.
func (s *serveServer) liveControlBindingLabel(ctx context.Context, sessionID string) string {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return "unknown session"
	}
	label := sessionID
	if s == nil || s.store == nil {
		return label
	}
	sess, err := s.store.Get(ctx, sessionID)
	if err != nil || sess == nil {
		return label
	}
	if sess.Number > 0 {
		label = fmt.Sprintf("#%d", sess.Number)
	}
	if title := strings.TrimSpace(sess.PreferredShortTitle()); title != "" {
		label += fmt.Sprintf(" %q", title)
	}
	return label
}

// withLiveControlAuthority builds the tool authority for a routing turn: the
// session-control bindings on top of the settings binding every live turn gets. The
// authority is minted here and pinned to the session the call is bound to when the
// turn starts, then installed on the turn's context: only the host constructs it, so
// a model cannot forge it, and the four control tools validate against it rather
// than against the schema they registered. pass_to_workspace is not part of it — it
// needs no authority, because it only reports a request back to the host that built
// the turn.
//
// The flag is checked here as well as at the wiring, which is what keeps "no
// call-scoped control tools outside the control plane" a property of the code rather
// than of which call sites exist today: without it the three session-control tools
// cannot be installed by any caller.
func (s *serveServer) withLiveControlAuthority(ctx context.Context, record *liveSession, sessionID string) context.Context {
	ctx = s.withLiveSettingsContext(core.ContextWithSessionID(ctx, sessionID), record, sessionID)
	if record == nil || sessionID == "" || !s.liveConfig().ControlAuthorityAllowed() {
		return ctx
	}
	ctx = tools.ContextWithSessionDirectory(ctx, sessionID, s.sessionDirectoryForTool)
	ctx = tools.ContextWithLiveNewSession(ctx, sessionID, s.liveNewSessionForTool(record))
	ctx = tools.ContextWithLiveSwitchSession(ctx, sessionID, s.liveSwitchSessionForTool(record))
	return livecontrol.ContextWithLiveModels(ctx, sessionID, s.liveModelControlForTool(record, sessionID))
}

// withLiveModelAuthority installs only model-control authority for the
// restricted classifier model resolver, leaving session mutations unreachable.
func (s *serveServer) withLiveModelAuthority(ctx context.Context, record *liveSession, sessionID string) context.Context {
	ctx = core.ContextWithSessionID(ctx, sessionID)
	if record == nil || sessionID == "" || !s.liveConfig().ControlAuthorityAllowed() {
		return ctx
	}
	return livecontrol.ContextWithLiveModels(ctx, sessionID, s.liveModelControlForTool(record, sessionID))
}

func (s *serveServer) liveModelControlForTool(record *liveSession, sessionID string) livecontrol.LiveModelControlFunc {
	return func(ctx context.Context, target, query, provider string, currentOnly bool) (string, error) {
		return s.liveModelControl(ctx, record, sessionID, target, query, provider, currentOnly)
	}
}

func (s *serveServer) runLiveRoute(ctx context.Context, record *liveSession, sessionID string, request live.RouteRequest) (live.RouteResult, error) {
	return livecontrol.NewExecutor(liveControlHost{s, record}).Run(ctx, sessionID, request)
}

func (s *serveServer) resolveLiveSwitch(ctx context.Context, record *liveSession, sessionID string, request live.RouteRequest) (livecontrol.SwitchOutcome, error) {
	return livecontrol.NewExecutor(liveControlHost{s, record}).ResolveSwitch(ctx, sessionID, request)
}

func (s *serveServer) resolveLiveModel(ctx context.Context, record *liveSession, sessionID string, request live.RouteRequest) (livecontrol.ModelOutcome, error) {
	return livecontrol.NewExecutor(liveControlHost{s, record}).ResolveModel(ctx, sessionID, request)
}

// liveControlTarget decides which provider and model answer one routing turn.
//
// useFast reports that no dedicated choice was made, in which case the lane follows
// the provider's fast model — the dial it shares with auto-titling, interrupt
// classification and memory mining. A dedicated choice exists so this lane can be
// pointed at a model that calls tools reliably without retuning any of those.
//
// A model named on its own stays with the provider that would have answered anyway:
// naming a model must not silently move the lane to another vendor, and the bound
// conversation's own provider is the one whose credentials are known to work.
func liveControlTarget(cfg config.LiveConfig, sessionProvider, defaultProvider string) (provider, model string, useFast bool) {
	provider = strings.TrimSpace(cfg.ControlProvider)
	model = strings.TrimSpace(cfg.ControlModel)
	if provider == "" && model == "" {
		return "", "", true
	}
	if provider == "" {
		provider = strings.TrimSpace(sessionProvider)
		if provider == "" {
			provider = strings.TrimSpace(defaultProvider)
		}
	}
	return provider, model, false
}
