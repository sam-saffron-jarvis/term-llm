package serve

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/livecontrol"
	"github.com/term-llm/term-llm/internal/classify/backends"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/live"
	liveclassify "github.com/term-llm/term-llm/internal/live/classify"
)

const (
	liveClassifyDefaultTimeout = 3 * time.Second
	liveClassifyTimeoutMargin  = 2 * time.Second
	liveClassifyMaxTimeout     = live.RouteCallTimeout - livecontrol.TurnTimeout - liveClassifyTimeoutMargin
)

// newLiveClassifyBackend constructs the live router's classification backend.
var newLiveClassifyBackend backends.Factory = backends.New

// closeLiveDecisionStore closes the decision store on server shutdown. A nil
// store (logging disabled or classify not selected) is a no-op.
func closeLiveDecisionStore(store *liveclassify.DecisionStore) {
	if store == nil {
		return
	}
	if err := store.Close(); err != nil {
		log.Printf("[serve] close live decision store: %v", err)
	}
}

func prepareLiveClassify(cfg *config.Config) (*liveclassify.Classifier, *liveclassify.DecisionStore, error) {
	if cfg == nil || cfg.Live.ControlPlane != config.LiveControlPlaneClassify {
		return nil, nil, nil
	}
	provider, err := cfg.Classify.ResolveProvider(cfg.Live.Classify.Provider)
	if err != nil {
		return nil, nil, fmt.Errorf("live classify provider: %w", err)
	}
	timeout, err := backends.ProviderTimeout(provider)
	if err != nil {
		return nil, nil, err
	}
	// The classifier and the optional switch resolver share the controller's
	// routing deadline. Leave enough budget for the resolver and a small handoff
	// margin even when the selected provider has a longer explicit timeout.
	// The provider type's default timeout is not an explicit choice, so it
	// yields to the live default.
	if provider.TimeoutSeconds == provider.DefaultTimeoutSeconds() {
		timeout = liveClassifyDefaultTimeout
	}
	if timeout > liveClassifyMaxTimeout {
		log.Printf("[serve] live classify timeout %s exceeds routing budget; clamping to %s", timeout, liveClassifyMaxTimeout)
		timeout = liveClassifyMaxTimeout
	}
	client, err := backends.Open(provider, backends.Overrides{Timeout: timeout}, newLiveClassifyBackend)
	if err != nil {
		return nil, nil, fmt.Errorf("live classify provider: %w", err)
	}
	classifier := &liveclassify.Classifier{Client: client, Model: provider.Model}
	if !cfg.Live.Classify.LogDecisions {
		return classifier, nil, nil
	}
	diagnosticsDir := config.GetDiagnosticsDir()
	if err := os.MkdirAll(diagnosticsDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("create live diagnostics directory: %w", err)
	}
	if err := os.Chmod(diagnosticsDir, 0o700); err != nil {
		return nil, nil, fmt.Errorf("secure live diagnostics directory: %w", err)
	}
	store, err := liveclassify.OpenDecisionStore(filepath.Join(diagnosticsDir, "live.db"))
	if err != nil {
		return nil, nil, err
	}
	return classifier, store, nil
}

func (s *serveServer) newLiveClassifyRouter(record *liveSession) live.Router {
	router := livecontrol.NewClassifyRouter(liveControlHost{s, record}, s.liveClassifier, s.liveDecisionStore)
	router.Resolver = func() func(context.Context, string, live.RouteRequest) (livecontrol.SwitchOutcome, error) {
		return func(ctx context.Context, sessionID string, request live.RouteRequest) (livecontrol.SwitchOutcome, error) {
			return s.resolveLiveSwitch(ctx, record, sessionID, request)
		}
	}
	router.ModelResolver = func() func(context.Context, string, live.RouteRequest) (livecontrol.ModelOutcome, error) {
		return func(ctx context.Context, sessionID string, request live.RouteRequest) (livecontrol.ModelOutcome, error) {
			return s.resolveLiveModel(ctx, record, sessionID, request)
		}
	}
	return router
}

func (s *serveServer) liveClassifyState(ctx context.Context, sessionID string, request live.RouteRequest) liveclassify.State {
	state := liveclassify.State{Message: request.Input, TranscriptDelta: request.TranscriptDelta}
	if runs := s.ensureResponseRuns(); runs != nil {
		if run := runs.activeRun(sessionID); run != nil {
			state.ActiveRun = true
			run.mu.Lock()
			if index := run.currentToolGroup; index >= 0 && index < len(run.recoveryMessages) {
				tools := run.recoveryMessages[index].Tools
				for i := len(tools) - 1; i >= 0; i-- {
					if tools[i].Status == "running" || tools[i].EndedAt == 0 {
						state.ActiveTool = tools[i].Name
						break
					}
				}
			}
			run.mu.Unlock()
		}
	}
	if s.store != nil {
		if current, err := s.store.Get(ctx, sessionID); err == nil && current != nil {
			state.CurrentSessionTitle = current.PreferredShortTitle()
		}
		if entries, err := s.sessionDirectory(ctx, sessionDirectoryQuery{Limit: liveclassify.MaxRecentSessionTitles}); err == nil {
			for _, entry := range entries {
				if title := strings.TrimSpace(entry.Title); title != "" {
					state.RecentSessionTitles = append(state.RecentSessionTitles, title)
				}
			}
		}
	}
	return state.Bounded()
}

func (s *serveServer) liveClassifyStatus(ctx context.Context) (string, error) {
	entries, err := s.sessionDirectory(ctx, sessionDirectoryQuery{Limit: 10})
	if err != nil {
		return "", fmt.Errorf("live status sessions: %w", err)
	}
	var running, recent []string
	for _, entry := range entries {
		label := liveStatusSessionLabel(entry)
		if entry.Running {
			running = append(running, label)
		} else if len(recent) < 3 {
			recent = append(recent, label)
		}
	}
	var activeJobs, recentJobs []string
	if s.jobsV2 != nil {
		jobs, _, listErr := s.jobsV2.ListJobs(100, 0)
		runs, _, runsErr := s.jobsV2.ListRunSummaries("", 10, 0)
		if listErr != nil || runsErr != nil {
			if listErr != nil {
				log.Printf("[serve] live status jobs unavailable: %v", listErr)
			} else {
				log.Printf("[serve] live status job runs unavailable: %v", runsErr)
			}
		} else {
			names := make(map[string]string, len(jobs))
			for _, job := range jobs {
				names[job.ID] = job.Name
			}
			for _, run := range runs {
				name := strings.TrimSpace(names[run.JobID])
				if name == "" {
					name = "a scheduled job"
				}
				switch run.Status {
				case jobsV2RunQueued, jobsV2RunClaimed, jobsV2RunRunning:
					activeJobs = append(activeJobs, name)
				default:
					if len(recentJobs) < 2 {
						recentJobs = append(recentJobs, name+" "+string(run.Status))
					}
				}
			}
		}
	}
	parts := []string{}
	if len(running) > 0 || len(activeJobs) > 0 {
		active := append([]string{}, running...)
		active = append(active, activeJobs...)
		parts = append(parts, "Currently running: "+strings.Join(active, ", ")+".")
	} else {
		parts = append(parts, "Nothing is running right now.")
	}
	completed := append(recent, recentJobs...)
	if len(completed) > 0 {
		parts = append(parts, "Recent: "+strings.Join(completed[:min(3, len(completed))], ", ")+".")
	}
	return strings.Join(parts, " "), nil
}

func liveStatusSessionLabel(entry sessionDirectoryEntry) string {
	label := strings.TrimSpace(entry.Title)
	if label == "" {
		if entry.Number > 0 {
			return fmt.Sprintf("session #%d", entry.Number)
		}
		return "an untitled session"
	}
	if entry.Number > 0 {
		return fmt.Sprintf("session #%d %s", entry.Number, label)
	}
	return label
}
