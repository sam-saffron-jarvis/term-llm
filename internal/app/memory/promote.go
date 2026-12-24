package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/engine"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	// DefaultRecentMaxBytes caps recent.md for every command that writes it.
	DefaultRecentMaxBytes         = 10000
	defaultInitialPromoteLookback = 7 * 24 * time.Hour
)

// PromoteOptions configures `memory promote`.
type PromoteOptions struct {
	Env
	Since          time.Duration
	RecentMaxBytes int
	Model          string
}

type memoryPromoteOptions struct {
	Agent          string
	Since          time.Duration
	RecentMaxBytes int
	Model          string
	DryRun         bool
	QuietNothing   bool
}

// Promote promotes recently changed fragments into recent.md.
func Promote(opts PromoteOptions) error {
	env := opts.Env
	if _, err := recentBudget("--recent-max-bytes", opts.RecentMaxBytes, 1); err != nil {
		return err
	}

	cfg, err := env.LoadConfig()
	if err != nil {
		return err
	}

	env, err = env.withProtection(cfg)
	if err != nil {
		return err
	}

	if err := env.ApplyAskProviderOverrides(cfg); err != nil {
		return err
	}
	if strings.TrimSpace(opts.Model) != "" {
		cfg.ApplyOverrides("", strings.TrimSpace(opts.Model))
	}

	store, err := env.OpenStore()
	if err != nil {
		return err
	}
	defer store.Close()

	_, err = runMemoryPromoteFlow(context.Background(), env, cfg, nil, store, memoryPromoteOptions{
		Agent:          env.AgentFilter(),
		Since:          opts.Since,
		RecentMaxBytes: opts.RecentMaxBytes,
		Model:          strings.TrimSpace(opts.Model),
		DryRun:         env.DryRun,
	})
	return err
}

// runMemoryPromoteFlow uses engine when given one, and otherwise builds one only
// if there is evidence to send: an idle run needs no provider.
func runMemoryPromoteFlow(ctx context.Context, env Env, cfg *config.Config, engine *engine.Engine, store *memorydb.Store, opts memoryPromoteOptions) (int, error) {
	var err error
	env, err = env.withProtection(cfg)
	if err != nil {
		return 0, err
	}

	agentName := strings.TrimSpace(opts.Agent)
	if agentName == "" {
		agentName = env.ResolveAgent("")
	}

	maxBytes := opts.RecentMaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultRecentMaxBytes
	}

	recentPath, err := resolveAgentRecentPath(env, cfg, agentName)
	if err != nil {
		return 0, err
	}

	promoted := 0
	editor := recentEditor{
		Store: store, Agent: agentName, Path: recentPath, MaxBytes: maxBytes, DryRun: opts.DryRun, Protection: env.protection,
		Collect: func(now time.Time, missing bool) (recentInput, error) {
			input, count, err := collectPromoteInput(ctx, env, cfg, store, agentName, opts.Since, now, missing)
			promoted = count
			return input, err
		},
		Propose: func(prompt string) ([]json.RawMessage, error) {
			if engine == nil {
				provider, err := llm.NewProvider(cfg)
				if err != nil {
					return nil, err
				}
				engine = env.NewEngine(provider, cfg)
			}
			return requestRecentEdits(ctx, engine, opts.Model, prompt, maxBytes, env.debugRaw(), env.protection)
		},
	}
	if err := editor.run(ctx); err != nil {
		return 0, err
	}
	if promoted == 0 && !opts.QuietNothing {
		fmt.Println("Nothing to promote: no changed fragments.")
	}
	if promoted > 0 && !opts.DryRun {
		fmt.Printf("Promoted %d fragments into recent.md\n", promoted)
	}
	return promoted, nil
}

// collectPromoteInput supplies every fragment changed since the last promotion.
// For a missing file it adds other recent fragments, without moving a checkpoint
// for them.
func collectPromoteInput(ctx context.Context, env Env, cfg *config.Config, store *memorydb.Store, agentName string, since time.Duration, now time.Time, missing bool) (input recentInput, promoted int, err error) {
	changed, cutoff, err := collectPromoteChangedFragments(ctx, store, agentName, since, now)
	if err != nil {
		return input, 0, err
	}
	changed = env.protection.included(changed)
	var others []memorydb.Fragment
	if missing {
		if others, err = listRecentFragments(ctx, store, agentName, env.protection); err != nil {
			return input, 0, err
		}
		others = slices.DeleteFunc(others, func(frag memorydb.Fragment) bool {
			return slices.ContainsFunc(changed, func(c memorydb.Fragment) bool { return c.ID == frag.ID })
		})
	}
	if len(changed)+len(others) == 0 {
		return input, 0, nil
	}

	var sessions session.Store
	if env.SessionStoreConfig != nil {
		// Sessions only date mined facts. Without them those facts may be added
		// but cannot change anything.
		if opened, err := openReadOnlySessionStore(env, cfg); err == nil {
			defer opened.Close()
			sessions = opened
		}
	}
	var evidence recentEvidence
	if err := evidence.addFragments(ctx, store, sessions, changed, math.MaxInt, env.protection); err != nil {
		return input, 0, err
	}
	if err := evidence.addFragments(ctx, store, sessions, others, DefaultUpdateRecentFragmentChars, env.protection); err != nil {
		return input, 0, err
	}
	input.Evidence, input.Sources = evidence.String(), evidence.sources

	if len(changed) == 0 {
		return input, 0, nil
	}
	if since > 0 {
		// A --since window can be narrower than the backlog. Fragments it left
		// unread must not be marked promoted.
		backlog, _, err := collectPromoteChangedFragments(ctx, store, agentName, 0, now)
		if err != nil {
			return input, 0, err
		}
		if slices.ContainsFunc(env.protection.included(backlog), func(frag memorydb.Fragment) bool { return !frag.UpdatedAt.After(cutoff) }) {
			return input, len(changed), nil
		}
	}
	input.Checkpoints = []memorydb.MetaUpdate{{Key: memoryPromoteMetaKey(agentName), Value: now.Format(time.RFC3339Nano), Merge: memorydb.MetaMaxTime}}
	return input, len(changed), nil
}

func collectPromoteChangedFragments(ctx context.Context, store *memorydb.Store, agentName string, since time.Duration, now time.Time) ([]memorydb.Fragment, time.Time, error) {
	cutoff, err := resolvePromotionCutoff(ctx, store, agentName, since, now)
	if err != nil {
		return nil, time.Time{}, err
	}

	// Since filters creation time, not edits. Compare update instants below:
	// persisted timestamps may have different UTC offsets and cannot safely be
	// filtered by a lexical SQL timestamp comparison.
	fragments, err := store.ListFragments(ctx, memorydb.ListOptions{Agent: agentName})
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("list fragments for promote: %w", err)
	}

	changed := make([]memorydb.Fragment, 0, len(fragments))
	for _, frag := range fragments {
		if frag.UpdatedAt.After(cutoff) && !frag.UpdatedAt.After(now) {
			changed = append(changed, frag)
		}
	}
	return changed, cutoff, nil
}

func shouldRunAutoPromote(ctx context.Context, store *memorydb.Store, agent string, every time.Duration) (bool, error) {
	if every <= 0 {
		return true, nil
	}
	agent = strings.TrimSpace(agent)
	if agent == "" {
		agent = sessionAgentOrDefault("")
	}

	value, err := store.GetMeta(ctx, memoryPromoteMetaKey(agent))
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(value) == "" {
		return true, nil
	}

	lastPromotedAt, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return true, nil
	}

	return time.Since(lastPromotedAt) >= every, nil
}

func resolvePromotionCutoff(ctx context.Context, store *memorydb.Store, agent string, since time.Duration, now time.Time) (time.Time, error) {
	if since > 0 {
		return now.Add(-since), nil
	}

	lastPromoted, err := store.GetMeta(ctx, memoryPromoteMetaKey(agent))
	if err != nil {
		return time.Time{}, fmt.Errorf("get last promoted timestamp: %w", err)
	}
	if strings.TrimSpace(lastPromoted) == "" {
		return now.Add(-defaultInitialPromoteLookback), nil
	}

	parsed, err := time.Parse(time.RFC3339, lastPromoted)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: invalid last promoted timestamp for %s (%q), defaulting to 7d lookback\n", agent, lastPromoted)
		return now.Add(-defaultInitialPromoteLookback), nil
	}
	return parsed, nil
}

func resolveAgentRecentPath(env Env, cfg *config.Config, agentName string) (string, error) {
	agentName = strings.TrimSpace(agentName)
	if agentName == "" {
		agentName = env.ResolveAgent("")
	}

	agent, err := env.LoadAgent(agentName, cfg)
	if err == nil && agent != nil {
		sourcePath := strings.TrimSpace(agent.SourcePath)
		if sourcePath != "" && !strings.HasPrefix(sourcePath, "builtin:") {
			return filepath.Join(sourcePath, "memory", "recent.md"), nil
		}
	}

	configDir, err := config.GetConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve config dir: %w", err)
	}
	return filepath.Join(configDir, "agents", agentName, "memory", "recent.md"), nil
}

func memoryPromoteMetaKey(agent string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		agent = sessionAgentOrDefault("")
	}
	return "last_promoted_at_" + agent
}
