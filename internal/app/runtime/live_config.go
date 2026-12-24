package runtime

import (
	"fmt"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/agents"
	"github.com/term-llm/term-llm/internal/config"
)

// LiveConfig publishes immutable *config.Config snapshots for long-lived hosts
// so runtime preference updates apply cleanly on subsequent requests without
// mutating a shared Config concurrently or weakening in-memory policies.
type LiveConfig struct {
	mu      sync.Mutex
	current atomic.Pointer[config.Config]
}

// Current returns the latest published config snapshot, or fallback before any
// live update has been committed.
func (c *LiveConfig) Current(fallback *config.Config) *config.Config {
	if c != nil {
		if cfg := c.current.Load(); cfg != nil {
			return cfg
		}
	}
	return fallback
}

// UpdateAgentPreference validates against the active policy as well as the
// on-disk settings. Only explicit edits propagate into the running server:
// replacing the whole preference could discard stricter in-memory policies.
func (c *LiveConfig) UpdateAgentPreference(fallback *config.Config, name string, patch config.AgentPreferencePatch, revision string) (config.AgentPreferenceUpdateResult, error) {
	c.mu.Lock()
	defer c.mu.Unlock()

	base := c.Current(fallback)
	var current config.AgentPreference
	if base != nil {
		current = base.Agents.Preferences[name]
	}
	updated, keep := config.ApplyAgentPreferencePatch(current, patch)
	if len(updated.ToolsEnabled) != 0 && len(updated.ToolsDisabled) != 0 {
		return config.AgentPreferenceUpdateResult{}, fmt.Errorf("%w: clear the other active tool list before switching modes", config.ErrInvalidAgentPreference)
	}
	result, err := config.UpdateAgentPreferences(name, patch, revision)
	if err != nil || reflect.DeepEqual(current, updated) {
		return result, err
	}
	// An external edit may already have set the desired value on disk. The
	// live change still needs to invalidate warm sessions in that case.
	next := CloneConfig(base)
	if keep {
		if next.Agents.Preferences == nil {
			next.Agents.Preferences = make(map[string]config.AgentPreference)
		}
		next.Agents.Preferences[name] = cloneAgentPreference(updated)
	} else {
		delete(next.Agents.Preferences, name)
	}
	c.current.Store(next)
	result.Changed = true
	return result, nil
}

// LiveConfigRef binds a long-lived runner to an optional LiveConfig and keeps
// its agent registry preferences synchronized without races.
type LiveConfigRef struct {
	mu   sync.Mutex
	src  *LiveConfig
	last *config.Config
}

// Set attaches a LiveConfig source to this runner.
func (r *LiveConfigRef) Set(src *LiveConfig) {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.src = src
	r.mu.Unlock()
}

// Sync returns the active config (or fallback) and updates reg's preferences
// whenever the published snapshot changes.
func (r *LiveConfigRef) Sync(fallback *config.Config, reg *agents.Registry) *config.Config {
	if r == nil {
		return fallback
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	cfg := fallback
	if r.src != nil {
		if live := r.src.Current(fallback); live != nil {
			cfg = live
		}
	}
	if cfg != nil && cfg != r.last && reg != nil {
		reg.SetPreferences(cfg.Agents.Preferences)
		r.last = cfg
	}
	return cfg
}

func cloneAgentPreference(pref config.AgentPreference) config.AgentPreference {
	out := pref
	if pref.ToolsEnabled != nil {
		out.ToolsEnabled = append([]string(nil), pref.ToolsEnabled...)
	}
	if pref.ToolsDisabled != nil {
		out.ToolsDisabled = append([]string(nil), pref.ToolsDisabled...)
	}
	if pref.MCP != nil {
		s := append([]string{}, *pref.MCP...)
		out.MCP = &s
	}
	if pref.ShellAllow != nil {
		out.ShellAllow = append([]string(nil), pref.ShellAllow...)
	}
	if pref.ShellAutoRun != nil {
		v := *pref.ShellAutoRun
		out.ShellAutoRun = &v
	}
	if pref.SpawnMaxParallel != nil {
		v := *pref.SpawnMaxParallel
		out.SpawnMaxParallel = &v
	}
	if pref.SpawnMaxDepth != nil {
		v := *pref.SpawnMaxDepth
		out.SpawnMaxDepth = &v
	}
	if pref.SpawnTimeout != nil {
		v := *pref.SpawnTimeout
		out.SpawnTimeout = &v
	}
	if pref.SpawnAllowedAgents != nil {
		out.SpawnAllowedAgents = append([]string(nil), pref.SpawnAllowedAgents...)
	}
	if pref.AllowedModels != nil {
		out.AllowedModels = append([]string(nil), pref.AllowedModels...)
	}
	if pref.MaxTurns != nil {
		v := *pref.MaxTurns
		out.MaxTurns = &v
	}
	if pref.Search != nil {
		v := *pref.Search
		out.Search = &v
	}
	return out
}
