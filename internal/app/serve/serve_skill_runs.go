package serve

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	runpkg "github.com/term-llm/term-llm/internal/run"
)

// serveSkillRuns owns isolated-run admission, retention, and shutdown. Its zero
// value is ready for use. The kernel retains execution and response admission,
// which share runtime locks with non-skill requests.
type serveSkillRuns struct {
	skillRunsMu             sync.Mutex
	skillRuns               map[string]*serveSkillRun
	skillRunsWG             sync.WaitGroup
	skillRunsStopping       bool
	skillRunRetention       time.Duration
	skillChildRunnerFactory func(sessionID string, runtime *serveRuntime) (runpkg.ChildRunner, error)
}

func (s *serveSkillRuns) serveSkillRunRetentionDuration() time.Duration {
	if s.skillRunRetention > 0 {
		return s.skillRunRetention
	}
	return defaultServeSkillRunRetention
}

func (s *serveSkillRuns) registerServeSkillRun(run *serveSkillRun) error {
	if run == nil {
		return fmt.Errorf("skill run is nil")
	}
	s.skillRunsMu.Lock()
	defer s.skillRunsMu.Unlock()
	if s.skillRunsStopping {
		return errServeSkillRunsStopping
	}
	for _, existing := range s.skillRuns {
		if existing.SessionID != run.SessionID {
			continue
		}
		if run.ClientMessageID != "" && existing.ClientMessageID == run.ClientMessageID {
			return errServeSkillRunActive
		}
		existing.mu.Lock()
		active := existing.Status == "running" || existing.Status == "cancelling"
		existing.mu.Unlock()
		if active {
			return errServeSkillRunActive
		}
	}
	if s.skillRuns == nil {
		s.skillRuns = make(map[string]*serveSkillRun)
	}
	s.skillRuns[run.ID] = run
	s.skillRunsWG.Add(1)
	return nil
}

func (s *serveSkillRuns) scheduleServeSkillRunCleanup(run *serveSkillRun) {
	if run == nil {
		return
	}
	run.mu.Lock()
	if run.cleanupTimer != nil {
		run.cleanupTimer.Stop()
	}
	run.cleanupTimer = time.AfterFunc(s.serveSkillRunRetentionDuration(), func() {
		s.skillRunsMu.Lock()
		defer s.skillRunsMu.Unlock()
		if s.skillRuns[run.ID] != run {
			return
		}
		run.mu.Lock()
		defer run.mu.Unlock()
		if run.Status == "running" || run.Status == "cancelling" {
			return
		}
		run.cleanupTimer = nil
		delete(s.skillRuns, run.ID)
	})
	run.mu.Unlock()
}

func (s *serveSkillRuns) clearServeSkillRuns() {
	s.skillRunsMu.Lock()
	defer s.skillRunsMu.Unlock()
	for id, run := range s.skillRuns {
		run.mu.Lock()
		if run.cleanupTimer != nil {
			run.cleanupTimer.Stop()
			run.cleanupTimer = nil
		}
		run.mu.Unlock()
		delete(s.skillRuns, id)
	}
}

func (s *serveSkillRuns) stopServeSkillRuns(ctx context.Context) error {
	s.skillRunsMu.Lock()
	s.skillRunsStopping = true
	runs := make([]*serveSkillRun, 0, len(s.skillRuns))
	for _, run := range s.skillRuns {
		runs = append(runs, run)
	}
	s.skillRunsMu.Unlock()

	for _, run := range runs {
		run.mu.Lock()
		if run.Status == "running" {
			run.Status = "cancelling"
		}
		cancel := run.cancel
		run.mu.Unlock()
		if cancel != nil {
			cancel()
		}
	}

	done := make(chan struct{})
	go func() {
		s.skillRunsWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		s.clearServeSkillRuns()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *serveSkillRuns) serveSkillRunByClientMessageID(sessionID, clientMessageID string) *serveSkillRun {
	clientMessageID = strings.TrimSpace(clientMessageID)
	if clientMessageID == "" {
		return nil
	}
	s.skillRunsMu.Lock()
	defer s.skillRunsMu.Unlock()
	for _, run := range s.skillRuns {
		if run != nil && run.SessionID == sessionID && run.ClientMessageID == clientMessageID {
			return run
		}
	}
	return nil
}

func (s *serveSkillRuns) getServeSkillRun(runID string) *serveSkillRun {
	s.skillRunsMu.Lock()
	defer s.skillRunsMu.Unlock()
	return s.skillRuns[runID]
}

func (s *serveSkillRuns) sessionSkillRunSnapshots(sessionID string) []map[string]any {
	s.skillRunsMu.Lock()
	var runs []*serveSkillRun
	for _, run := range s.skillRuns {
		if run.SessionID == sessionID {
			runs = append(runs, run)
		}
	}
	s.skillRunsMu.Unlock()
	result := make([]map[string]any, 0, len(runs))
	for _, run := range runs {
		result = append(result, run.snapshot())
	}
	return result
}

func (s *serveSkillRuns) serveSkillRunsAreStopping() bool {
	s.skillRunsMu.Lock()
	defer s.skillRunsMu.Unlock()
	return s.skillRunsStopping
}

func (s *serveServer) activeCommitSkillSessions() []string {
	s.skillRunsMu.Lock()
	var activeSkillSessions []string
	for _, run := range s.skillRuns {
		if run == nil {
			continue
		}
		run.mu.Lock()
		active := run.Status == "running" || run.Status == "cancelling"
		run.mu.Unlock()
		if active {
			activeSkillSessions = append(activeSkillSessions, run.SessionID)
		}
	}
	s.skillRunsMu.Unlock()
	return activeSkillSessions
}
