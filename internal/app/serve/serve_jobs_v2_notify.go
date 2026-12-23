package serve

import (
	"context"
	"fmt"
	"io"
	"log"
	"strings"

	appnotify "github.com/term-llm/term-llm/internal/app/notify"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/app/serve/jobnotice"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

func (s *serveServer) notifyJobsV2RunDone(ctx context.Context, run jobsV2Run, job jobsV2Job, status jobsV2RunStatus, result jobsV2RunResult, exitReason string, truncated bool, errText string) error {
	return servejobs.NotifyRunDone(ctx, jobsHTTPHostAdapter{server: s}, run, job, status, result, exitReason, truncated, errText)
}

func (s *serveServer) notifyQueuedAgentWeb(ctx context.Context, runID, sessionID, message string) error {
	return s.notifyQueuedAgentWebNotice(ctx, runID, sessionID, message, core.JobNotificationProvenance{})
}

// notifyQueuedAgentWebNotice delivers a queued-job completion notice to its
// originating web session.
func (s *serveServer) notifyQueuedAgentWebNotice(ctx context.Context, runID, sessionID, message string, info core.JobNotificationProvenance) error {
	sessionID, message = strings.TrimSpace(sessionID), strings.TrimSpace(message)
	if s == nil || sessionID == "" || message == "" {
		return nil
	}
	notice := jobnotice.New(runID, sessionID, message, info)
	if s.sessionMgr != nil {
		if rt, ok := s.sessionMgr.Get(sessionID); ok && rt != nil {
			return s.notifyLoadedSession(ctx, rt, notice)
		}
	}
	return notice.Save(ctx, s.store)
}

func (s *serveServer) notifyLoadedSession(ctx context.Context, rt *serveRuntime, notice jobnotice.Notice) error {
	steered := false
	if rt.hasActiveRun() {
		// Job completion is delivered as an steering only while the
		// originating session is already generating. Pass no classifier
		// provider so this best-effort notice cannot be upgraded into a
		// cancel/interrupt decision for the user's active run.
		message := core.MessageText(notice.Message)
		_, _, err := rt.InterruptMessage(ctx, core.UserText(message), message, notice.Message.ClientMessageID, nil, interruptDeliverySteer, engine.SteeringOriginJobNotification)
		steered = err == nil
	}
	if !steered && s.startQueuedAgentNotificationContinuation(ctx, rt, notice.SessionID, notice.Message) {
		return nil
	}
	return rt.saveJobNotices(notice)
}

func (s *serveServer) startQueuedAgentNotificationContinuation(ctx context.Context, rt *serveRuntime, sessionID string, notice core.Message) bool {
	// A cached web runtime does not make a headless jobs/API host an owner
	// of automatic UI turns. Preserve the notice via the caller's fallback.
	if s == nil || !s.cfg.ui || rt == nil || rt.hasActiveRun() {
		return false
	}
	model := strings.TrimSpace(rt.defaultModel)
	previousResponseID := strings.TrimSpace(rt.getLastResponseID())
	if previousResponseID == "" {
		previousResponseID = s.latestDurableResponseIDForSession(ctx, sessionID)
	}
	// Build the request the same way a typed message is built, so the model
	// has its tools (e.g. wait_for_jobs), turn limit and effort. A bare
	// request leaves claude-bin with no tool bridge and a single turn.
	request := responsesCreateRequest{Model: model}
	s.prepareResponseRuntimePlan(ctx, &request, sessionID, false)
	llmRequest := s.buildResponsesLLMRequest(request, rt, sessionID, true)
	run, err := s.startResponseRun(rt, true, false, []core.Message{notice}, llmRequest, sessionID, startResponseRunOptions{
		previousResponseID: previousResponseID,
		uiSession:          true,
	})
	if err != nil {
		log.Printf("[jobs-v2] queued agent notification continuation failed for session %s: %v", sessionID, err)
		return false
	}
	return run != nil
}

func (s *serveServer) notifyQueuedAgentTelegram(ctx context.Context, chatID int64, message string) error {
	if s == nil || s.cfgRef == nil || chatID == 0 || strings.TrimSpace(message) == "" {
		return nil
	}
	token, err := s.cfgRef.Serve.Telegram.TokenRef().Resolve()
	if err != nil {
		return fmt.Errorf("serve.telegram.token: %w", err)
	}
	if token == "" {
		return nil
	}
	if err := appnotify.SendTelegramMessage(ctx, token, chatID, message, ""); err != nil {
		return err
	}
	s.logTelegramNotifySession(ctx, chatID, message)
	return nil
}

func (s *serveServer) logTelegramNotifySession(ctx context.Context, chatID int64, message string) {
	deps := appnotify.Deps{InitSessionStore: func(cfg *config.Config, warnings io.Writer) (session.Store, func()) {
		return appruntime.InitSessionStoreWith(cfg, warnings, s.sessionStore)
	}}
	appnotify.LogTelegramNotifySession(ctx, deps, s.cfgRef, chatID, message, io.Discard)
}
