package serve

import (
	"context"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	servejobs "github.com/term-llm/term-llm/internal/app/serve/jobs"
	"github.com/term-llm/term-llm/internal/llm/core"
)

type jobsHTTPHostAdapter struct{ server *serveServer }

func (h jobsHTTPHostAdapter) ValidateJobAgent(name string) error {
	return h.server.validateJobAgent(name)
}
func (h jobsHTTPHostAdapter) NotifyQueuedAgentWeb(ctx context.Context, runID, sessionID, message string, info core.JobNotificationProvenance) error {
	return h.server.notifyQueuedAgentWebNotice(ctx, runID, sessionID, message, info)
}
func (h jobsHTTPHostAdapter) NotifyQueuedAgentTelegram(ctx context.Context, chatID int64, message string) error {
	return h.server.notifyQueuedAgentTelegram(ctx, chatID, message)
}
func (s *serveServer) jobsHTTP() *servejobs.HTTP {
	h := servejobs.NewHTTP(s.jobsV2, jobsHTTPHostAdapter{server: s}, s.cfg.jobsServer)
	return &h
}
func (s *serveServer) validateJobAgent(name string) error {
	if s.currentConfig() == nil {
		return nil
	}
	_, err := appruntime.LoadAgent(name, s.currentConfig())
	return err
}
