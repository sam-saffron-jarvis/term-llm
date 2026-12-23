// Package promptcache applies each chat's prompt cache lifetime and backs the /cache command.
//
// A one-hour cache write costs more than a five-minute one, so it only pays off
// for chats that are left idle and picked up again. Auto starts at five minutes
// and moves to an hour after the first longer pause. By then the cache has
// expired, so the switch adds only the higher write price.
package promptcache

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptcachedb"
)

// Usage is the /cache command syntax.
const Usage = "Usage: /cache [auto|5m|1h|stats]"

// ErrUnsupported reports a model without a selectable cache lifetime.
var ErrUnsupported = errors.New("cache lifetime only applies to Claude models on Anthropic's own API")

// Status describes one chat's setting.
type Status struct {
	Mode    string `json:"mode"`   // auto, 5m, or 1h
	Active  string `json:"active"` // lifetime of the next request: 5m or 1h
	Message string `json:"message"`
}

// now is replaced by tests.
var now = time.Now

// Bind applies the chat's setting to its own provider requests under ctx. The
// setting is read for each request, so a change takes effect during a run.
func Bind(ctx context.Context, store session.Store, sessionID, defaultMode string) context.Context {
	settings := session.PromptCache(store)
	if settings == nil || sessionID == "" {
		return ctx
	}
	return core.WithPromptCacheLifetime(ctx, sessionID, func(ctx context.Context) bool {
		state, err := settings.RecordRequest(ctx, sessionID, now())
		if err != nil {
			runtimeoutput.Debug("prompt cache setting unavailable; using 5 minutes", "session_id", sessionID, "error", err)
			return false
		}
		return active(effectiveMode(state, defaultMode), state) == config.PromptCacheLong
	}, func(ctx context.Context, at time.Time) {
		if err := settings.RecordUse(ctx, sessionID, at); err != nil {
			runtimeoutput.Debug("record prompt cache use failed", "session_id", sessionID, "error", err)
		}
	})
}

func effectiveMode(state promptcachedb.State, defaultMode string) string {
	if mode, err := config.ParsePromptCache(state.Mode); err == nil {
		return mode
	}
	if mode, err := config.ParsePromptCache(defaultMode); err == nil {
		return mode
	}
	return config.PromptCacheAuto
}

func active(mode string, state promptcachedb.State) string {
	paused := state.Paused || (!state.LastRequest.IsZero() && now().Sub(state.LastRequest) > promptcachedb.ShortLifetime)
	if mode == config.PromptCacheLong || (mode == config.PromptCacheAuto && paused) {
		return config.PromptCacheLong
	}
	return config.PromptCacheShort
}

// Command runs /cache with value, or reports the current setting when value is
// empty. contextTokens is the size of the chat's last request.
func Command(ctx context.Context, store session.Store, sessionID, defaultMode string, supported bool, value string, contextTokens int) (Status, error) {
	if !supported {
		return Status{}, ErrUnsupported
	}
	settings := session.PromptCache(store)
	state, err := settings.Load(ctx, sessionID)
	if err != nil {
		return Status{}, err
	}
	mode := effectiveMode(state, defaultMode)
	before := active(mode, state)
	if value == "" {
		status := Status{Mode: mode, Active: before}
		status.Message = "Cache lifetime: " + describe(status) + "."
		return status, nil
	}
	target, err := config.ParsePromptCache(value)
	if err != nil {
		return Status{}, errors.New(Usage)
	}
	// Choosing auto again keeps what it learned. Coming from a fixed lifetime it
	// starts over, so a cache that is still warm isn't rewritten.
	state.Paused = state.Paused && target == mode
	if err := settings.SetMode(ctx, sessionID, target, state.Paused); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Status{}, errors.New("this chat isn't saved yet; send a message first")
		}
		return Status{}, err
	}
	status := Status{Mode: target, Active: active(target, state)}
	status.Message = "Cache lifetime set to " + describe(status) + "."
	warm := !state.LastRequest.IsZero() && now().Sub(state.LastRequest) <= promptcachedb.ShortLifetime
	if before == config.PromptCacheShort && status.Active == config.PromptCacheLong && warm && contextTokens > 0 {
		status.Message += fmt.Sprintf(" The next message rewrites about %s cached tokens at the 1-hour price.", tokenCount(contextTokens))
	}
	return status, nil
}

func describe(status Status) string {
	switch {
	case status.Mode == config.PromptCacheShort:
		return "5 minutes"
	case status.Mode == config.PromptCacheLong:
		return "1 hour"
	case status.Active == config.PromptCacheLong:
		return "auto (now 1 hour, after a long pause)"
	default:
		return "auto (now 5 minutes, then 1 hour after a longer pause)"
	}
}

func tokenCount(tokens int) string {
	if tokens < 1000 {
		return fmt.Sprint(tokens)
	}
	return fmt.Sprintf("%dK", (tokens+500)/1000)
}
