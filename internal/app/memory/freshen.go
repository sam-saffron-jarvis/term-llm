package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/session"
)

const (
	DefaultUpdateRecentMaxInputChars = 120000
	// DefaultUpdateRecentTargetTokens gives update-recent the same cap as promote.
	DefaultUpdateRecentTargetTokens = DefaultRecentMaxBytes / memoryUpdateRecentBytesPerToken
	memoryUpdateRecentBytesPerToken = 4   // estimate
	memoryUpdateRecentLabelBytes    = 120 // session title or origin

	memoryUpdateRecentUserCharCap      = 2000
	memoryUpdateRecentAssistantCharCap = 2000

	DefaultUpdateRecentFragmentChars = 10000
)

// UpdateRecentOptions configures `memory update-recent`.
type UpdateRecentOptions struct {
	Env
	MaxInputChars int
	TargetTokens  int
	FragmentChars int
	Model         string
	File          string
}

type memoryUpdateRecentSession struct {
	ID        string
	Number    int64
	Status    session.SessionStatus
	UpdatedAt time.Time
	Origin    string
	Title     string
}

// UpdateRecent applies new session activity to recent.md.
func UpdateRecent(opts UpdateRecentOptions) error {
	env := opts.Env
	if opts.MaxInputChars <= 0 {
		return fmt.Errorf("--max-input-chars must be > 0")
	}
	maxBytes, err := recentBudget("--target-recent-tokens", opts.TargetTokens, memoryUpdateRecentBytesPerToken)
	if err != nil {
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

	agentName := env.ResolveAgent("")
	ctx := context.Background()

	store, err := env.OpenStore()
	if err != nil {
		return err
	}
	defer store.Close()

	sessStore, err := openReadOnlySessionStore(env, cfg)
	if err != nil {
		return err
	}
	defer sessStore.Close()

	recentPath, err := resolveUpdateRecentPath(env, opts.File, cfg, agentName)
	if err != nil {
		return err
	}

	editor := recentEditor{
		Store: store, Agent: agentName, Path: recentPath, MaxBytes: maxBytes, DryRun: env.DryRun, Protection: env.protection,
		Collect: func(now time.Time, missing bool) (recentInput, error) {
			return collectUpdateRecent(ctx, store, sessStore, agentName, opts, now, missing, env.protection)
		},
		Propose: func(prompt string) ([]json.RawMessage, error) {
			// An idle run needs no provider, so build one only when asked.
			provider, model, err := newMemoryUpdateRecentProvider(cfg, opts.Model)
			if err != nil {
				return nil, err
			}
			return requestRecentEdits(ctx, env.NewEngine(provider, cfg), model, prompt, maxBytes, env.debugRaw(), env.protection)
		},
	}
	return editor.run(ctx)
}

// collectUpdateRecent supplies unread messages, with recent fragments beside
// them for context. Fragments alone are evidence only when the file is missing.
func collectUpdateRecent(ctx context.Context, store *memorydb.Store, sessStore session.Store, agentName string, opts UpdateRecentOptions, now time.Time, missing bool, protection *memoryProtection) (recentInput, error) {
	lastUpdatedRecentAt, err := readLastUpdatedRecentAt(ctx, store, agentName)
	if err != nil {
		return recentInput{}, err
	}
	read, err := collectMemoryUpdateRecentInput(ctx, store, sessStore, agentName, lastUpdatedRecentAt, opts.MaxInputChars, protection)
	if err != nil {
		return recentInput{}, err
	}
	input := recentInput{Evidence: read.Text, Sources: read.Sources}
	for sessionID, offset := range read.Offsets {
		input.Checkpoints = append(input.Checkpoints, memorydb.MetaUpdate{Key: updateRecentOffsetMetaKey(sessionID), Value: strconv.Itoa(offset), Merge: memorydb.MetaMaxInt})
	}
	if read.Exhausted && (len(read.Offsets) > 0 || read.Changed) {
		// now predates the session listing, so activity that arrives during this
		// run remains eligible for the next one.
		next := nextUpdateRecentCheckpoint(now, read)
		input.Checkpoints = append(input.Checkpoints, memorydb.MetaUpdate{Key: memoryUpdateRecentMetaKey(agentName), Value: next.Format(time.RFC3339Nano), Merge: memorydb.MetaMaxTime})
	}
	if (len(input.Sources) == 0 && !missing) || opts.FragmentChars <= 0 {
		return input, nil
	}
	fragments, err := listRecentFragments(ctx, store, agentName, protection)
	if err != nil {
		return recentInput{}, err
	}
	evidence := recentEvidence{sources: input.Sources}
	evidence.WriteString(input.Evidence)
	if err := evidence.addFragments(ctx, store, sessStore, fragments, opts.FragmentChars, protection); err != nil {
		return recentInput{}, err
	}
	input.Evidence, input.Sources = evidence.String(), evidence.sources
	return input, nil
}

// resolveUpdateRecentPath returns the path to recent.md, honouring the -f flag.
func resolveUpdateRecentPath(env Env, file string, cfg *config.Config, agentName string) (string, error) {
	if f := strings.TrimSpace(file); f != "" {
		return f, nil
	}
	return resolveAgentRecentPath(env, cfg, agentName)
}

func newMemoryUpdateRecentProvider(cfg *config.Config, modelOverride string) (core.Provider, string, error) {
	modelOverride = strings.TrimSpace(modelOverride)
	if modelOverride == "" {
		provider, err := llm.NewFastProvider(cfg, cfg.DefaultProvider)
		if err != nil {
			return nil, "", err
		}
		if provider != nil {
			return provider, "", nil
		}
		provider, err = llm.NewProvider(cfg)
		if err != nil {
			return nil, "", err
		}
		return provider, "", nil
	}

	if strings.Contains(modelOverride, ":") {
		overrideProvider, overrideModel, err := llm.ParseProviderModel(modelOverride, cfg)
		if err != nil {
			return nil, "", err
		}
		cfg.ApplyOverrides(overrideProvider, overrideModel)
		provider, err := llm.NewProviderByName(cfg, overrideProvider, overrideModel)
		if err != nil {
			return nil, "", err
		}
		return provider, strings.TrimSpace(overrideModel), nil
	}

	cfg.ApplyOverrides("", modelOverride)
	provider, err := llm.NewProviderByName(cfg, cfg.DefaultProvider, modelOverride)
	if err != nil {
		return nil, "", err
	}
	return provider, modelOverride, nil
}

// nextUpdateRecentCheckpoint keeps the checkpoint at or before any active
// session deferred by this run, so the next run lists it again.
func nextUpdateRecentCheckpoint(runStart time.Time, input memoryUpdateRecentInput) time.Time {
	if !input.DeferredFrom.IsZero() && input.DeferredFrom.Before(runStart) {
		return input.DeferredFrom.UTC()
	}
	return runStart
}

// listUpdateRecentSessions returns the sessions to read, newest activity first,
// and the earliest UpdatedAt among active sessions deferred because a turn may
// still be writing to them (zero when none were deferred).
func listUpdateRecentSessions(ctx context.Context, sessStore session.Store, agentName string, updatedAtOrAfter time.Time, current *session.Session, now time.Time) ([]memoryUpdateRecentSession, time.Time, error) {
	summaries, err := listMemorySourceSessions(ctx, sessStore, agentName)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("list memory source sessions: %w", err)
	}

	// Some session writes store whole-second times. Reread the checkpoint's own
	// second; message offsets keep that from repeating anything.
	updatedAtOrAfter = updatedAtOrAfter.Truncate(time.Second)

	seen := map[string]struct{}{}
	var deferredFrom time.Time
	sessions := make([]memoryUpdateRecentSession, 0, len(summaries)+1)
	for _, summary := range summaries {
		// Keep custom stores that ignore List filters from leaking another
		// agent or an older session into this update. UpdatedAt is compared in
		// Go because existing SQLite rows may contain different UTC offsets.
		if sessionAgentOrDefault(summary.Agent) != agentName || (!updatedAtOrAfter.IsZero() && summary.UpdatedAt.Before(updatedAtOrAfter)) {
			continue
		}
		if activeSessionMayBeWriting(summary, now) {
			if deferredFrom.IsZero() || summary.UpdatedAt.Before(deferredFrom) {
				deferredFrom = summary.UpdatedAt
			}
			continue
		}

		sessions = append(sessions, memoryUpdateRecentSession{
			ID:        summary.ID,
			Number:    summary.Number,
			Status:    summary.Status,
			UpdatedAt: summary.UpdatedAt,
			Origin:    string(summary.Origin),
			Title:     summary.PreferredLongTitle(),
		})
		seen[summary.ID] = struct{}{}
	}

	if current != nil {
		if _, exists := seen[current.ID]; !exists && sessionAgentOrDefault(current.Agent) == agentName && (updatedAtOrAfter.IsZero() || !current.UpdatedAt.Before(updatedAtOrAfter)) {
			sessions = append(sessions, memoryUpdateRecentSession{
				ID:        current.ID,
				Number:    current.Number,
				Status:    current.Status,
				UpdatedAt: current.UpdatedAt,
			})
		}
	}

	sort.Slice(sessions, func(i, j int) bool {
		if sessions[i].UpdatedAt.Equal(sessions[j].UpdatedAt) {
			if sessions[i].Number == sessions[j].Number {
				return sessions[i].ID > sessions[j].ID
			}
			return sessions[i].Number > sessions[j].Number
		}
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})

	return sessions, deferredFrom, nil
}

type memoryUpdateRecentInput struct {
	Text      string
	Sources   []recentSource // one per numbered message in Text
	Offsets   map[string]int
	Exhausted bool
	// Changed reports a listed session newer than the checkpoint. Without one or
	// new offsets, moving the checkpoint would only be churn.
	Changed bool
	// DeferredFrom is the earliest UpdatedAt of a session skipped because a turn
	// may still be writing to it or because it is current. The next checkpoint must not
	// pass it, or the session would be filtered out until its next activity.
	DeferredFrom time.Time
}

func collectMemoryUpdateRecentInput(ctx context.Context, store *memorydb.Store, sessStore session.Store, agentName string, updatedAtOrAfter time.Time, maxInputChars int, protection *memoryProtection) (memoryUpdateRecentInput, error) {
	current, err := sessStore.GetCurrent(ctx)
	if err != nil {
		return memoryUpdateRecentInput{}, fmt.Errorf("get current session: %w", err)
	}

	sessions, deferredFrom, err := listUpdateRecentSessions(ctx, sessStore, agentName, updatedAtOrAfter, current, time.Now())
	if err != nil {
		return memoryUpdateRecentInput{}, err
	}

	currentID := ""
	if current != nil {
		currentID = current.ID
	}

	trackedOffsets := map[string]int{}
	var evidence recentEvidence
	exhausted := true
	changed := len(sessions) > 0 && sessions[0].UpdatedAt.After(updatedAtOrAfter) // newest first
	result := func(exhausted bool) memoryUpdateRecentInput {
		return memoryUpdateRecentInput{Text: evidence.String(), Sources: evidence.sources, Offsets: trackedOffsets, Exhausted: exhausted, Changed: changed, DeferredFrom: deferredFrom}
	}

	for i, sess := range sessions {
		startOffset, err := readUpdateRecentOffset(ctx, store, sess.ID)
		if err != nil {
			return memoryUpdateRecentInput{}, err
		}
		if currentID != "" && sess.ID == currentID {
			unread, err := sessStore.GetMessagesFrom(ctx, sess.ID, startOffset, 1)
			if err != nil {
				return memoryUpdateRecentInput{}, fmt.Errorf("check current session %s: %w", sess.ID, err)
			}
			if len(unread) > 0 && (deferredFrom.IsZero() || sess.UpdatedAt.Before(deferredFrom)) {
				deferredFrom = sess.UpdatedAt
			}
			continue
		}

		shown := sess
		shown.ID, shown.Origin, shown.Title = updateRecentLabel(protection, sess.ID), updateRecentLabel(protection, sess.Origin), updateRecentLabel(protection, sess.Title)
		const messagePageSize = 100
		headerWritten := false
		for {
			messages, err := sessStore.GetMessagesFrom(ctx, sess.ID, startOffset, messagePageSize)
			if err != nil {
				return memoryUpdateRecentInput{}, fmt.Errorf("get messages for session %s: %w", sess.ID, err)
			}
			for _, msg := range messages {
				msg.TextContent = protection.sanitize(msg.TextContent)
				stop, appendErr := appendUpdateRecentMessage(&evidence, maxInputChars, shown, &headerWritten, msg)
				if appendErr != nil {
					return memoryUpdateRecentInput{}, appendErr
				}
				if stop {
					// Retry this message in the next batch without advancing its offset.
					return result(false), nil
				}
				// Include skipped tool/empty rows, but never unread messages.
				startOffset = msg.Sequence + 1
				trackedOffsets[sess.ID] = startOffset
			}
			if len(messages) < messagePageSize {
				break
			}
			if evidence.Len() >= maxInputChars {
				return result(false), nil
			}
		}
		if evidence.Len() >= maxInputChars {
			exhausted = i == len(sessions)-1
			break
		}
	}

	return result(exhausted), nil
}

// appendUpdateRecentMessage stops before a message that cannot fit after earlier
// messages, so the caller can retry it without advancing the durable offset.
func appendUpdateRecentMessage(evidence *recentEvidence, maxInputChars int, sess memoryUpdateRecentSession, headerWritten *bool, msg session.Message) (bool, error) {
	line := formatUpdateRecentMessage(msg)
	if line == "" {
		return false, nil
	}
	source := recentSource{At: msg.CreatedAt}
	if msg.CreatedAt.IsZero() {
		source = recentSource{At: sess.UpdatedAt, Unresolved: true}
	}
	line = source.label(len(evidence.sources)+1) + " " + line
	prefix := "\n"
	if !*headerWritten {
		prefix = formatUpdateRecentSessionHeader(sess) + "\n"
		if evidence.Len() > 0 {
			prefix = "\n\n---\n\n" + prefix
		}
	}
	remaining := maxInputChars - evidence.Len() - len(prefix)
	if len(line) > remaining {
		if evidence.Len() > 0 {
			return true, nil
		}
		// A single message must not prevent progress. Keep the header and
		// role, and truncate its text to the byte budget on a UTF-8 boundary.
		role, text, _ := strings.Cut(line, ": ")
		textBudget := remaining - len(role) - 2
		if textBudget <= 0 {
			return false, fmt.Errorf("max-input-chars is too small for session %s header and message", sess.ID)
		}
		for textBudget > 0 && !utf8.RuneStart(text[textBudget]) {
			textBudget--
		}
		if textBudget == 0 {
			return false, fmt.Errorf("max-input-chars is too small for session %s message text", sess.ID)
		}
		line = role + ": " + text[:textBudget]
	}
	evidence.WriteString(prefix)
	evidence.WriteString(line)
	evidence.sources = append(evidence.sources, source)
	*headerWritten = true
	return false, nil
}

func formatUpdateRecentSessionHeader(sess memoryUpdateRecentSession) string {
	name := "#" + strconv.FormatInt(sess.Number, 10)
	if sess.Number <= 0 {
		name = sess.ID
	}
	fields := []string{fmt.Sprintf("Session %s - %s", name, updateRecentSessionState(sess.Status))}
	if sess.Origin != "" {
		fields = append(fields, sess.Origin)
	}
	if sess.Title != "" {
		fields = append(fields, strconv.Quote(sess.Title))
	}
	if !sess.UpdatedAt.IsZero() {
		fields = append(fields, "last activity "+sess.UpdatedAt.UTC().Format(time.RFC3339))
	}
	return "[" + strings.Join(fields, " - ") + "]"
}

// updateRecentLabel makes untrusted session metadata safe for the header line.
func updateRecentLabel(protection *memoryProtection, text string) string {
	text = strings.Join(strings.Fields(protection.sanitize(text)), " ")
	for len(text) > memoryUpdateRecentLabelBytes {
		_, size := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-size]
	}
	return text
}

func formatUpdateRecentMessage(msg session.Message) string {
	switch msg.Role {
	case core.RoleUser:
		if text := truncateUpdateRecentText(msg.TextContent, memoryUpdateRecentUserCharCap, false); text != "" {
			return "User: " + indentEvidence(text)
		}
	case core.RoleAssistant:
		if text := truncateUpdateRecentText(msg.TextContent, memoryUpdateRecentAssistantCharCap, true); text != "" {
			return "Assistant: " + indentEvidence(text)
		}
	}
	return ""
}

func truncateUpdateRecentText(text string, maxChars int, ellipsis bool) string {
	text = strings.TrimSpace(text)
	if text == "" || maxChars <= 0 {
		return ""
	}
	runes := []rune(text)
	if len(runes) <= maxChars {
		return text
	}
	trimmed := string(runes[:maxChars])
	if ellipsis {
		return trimmed + "..."
	}
	return trimmed
}

func updateRecentSessionState(status session.SessionStatus) string {
	switch status {
	case session.StatusComplete:
		return "completed"
	case session.StatusActive:
		return "active"
	case session.StatusError:
		return "error"
	case session.StatusInterrupted:
		return "interrupted"
	default:
		state := strings.TrimSpace(string(status))
		if state == "" {
			return "unknown"
		}
		return state
	}
}

func readLastUpdatedRecentAt(ctx context.Context, store *memorydb.Store, agentName string) (time.Time, error) {
	value, err := store.GetMeta(ctx, memoryUpdateRecentMetaKey(agentName))
	if err != nil {
		return time.Time{}, fmt.Errorf("get last update-recent timestamp: %w", err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: invalid last update-recent timestamp for %s (%q), defaulting to zero\n", agentName, value)
		return time.Time{}, nil
	}
	return parsed, nil
}

func readUpdateRecentOffset(ctx context.Context, store *memorydb.Store, sessionID string) (int, error) {
	value, err := store.GetMeta(ctx, updateRecentOffsetMetaKey(sessionID))
	if err != nil {
		return 0, fmt.Errorf("get update-recent offset for session %s: %w", sessionID, err)
	}
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, nil
	}
	offset, err := strconv.Atoi(value)
	if err != nil || offset < 0 {
		fmt.Fprintf(os.Stderr, "warning: invalid update-recent offset for session %s (%q), defaulting to 0\n", sessionID, value)
		return 0, nil
	}
	return offset, nil
}

func memoryUpdateRecentMetaKey(agentName string) string {
	agentName = strings.TrimSpace(agentName)
	if agentName == "" {
		agentName = sessionAgentOrDefault("")
	}
	return "update_recent_exhausted_at_" + agentName
}

func updateRecentOffsetMetaKey(sessionID string) string {
	return "update_recent_offset_" + strings.TrimSpace(sessionID)
}
