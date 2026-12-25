package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	jobspkg "github.com/term-llm/term-llm/internal/jobs"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
)

type testHTTPHost struct {
	agent, runID, sessionID, message string
	chatID                           int64
	info                             core.JobNotificationProvenance
	err                              error
}

func (h *testHTTPHost) ValidateJobAgent(name string) error {
	h.agent = name
	return h.err
}

func (h *testHTTPHost) NotifyQueuedAgentWeb(_ context.Context, runID, sessionID, message string, info core.JobNotificationProvenance) error {
	h.runID, h.sessionID, h.message, h.info = runID, sessionID, message, info
	return h.err
}

func (h *testHTTPHost) NotifyQueuedAgentTelegram(_ context.Context, chatID int64, message string) error {
	h.chatID, h.message = chatID, message
	return h.err
}

func TestJobsHTTPValidatesAgentThroughHost(t *testing.T) {
	mgr, err := NewManager(":memory:", 0, nil, nil)
	must.NoErr(t, err)
	defer func() { _ = mgr.Close() }()
	host := &testHTTPHost{err: errors.New("agent unavailable")}
	h := NewHTTP(mgr, host, "")
	w := webtest.Serve(h.Jobs, webtest.JSON(http.MethodPost, "/v2/jobs", `{"runner_type":"llm","runner_config":{"agent_name":"planner"}}`))
	if host.agent != "planner" || w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "agent unavailable") {
		t.Fatalf("agent = %q, response = %d %s", host.agent, w.Code, w.Body.String())
	}
}

func TestJobsHTTPNotificationDeliveryUsesHost(t *testing.T) {
	for _, origin := range []string{tools.QueueAgentOriginWeb, tools.QueueAgentOriginTelegram} {
		t.Run(origin, func(t *testing.T) {
			wantErr := errors.New("delivery failed")
			host := &testHTTPHost{err: wantErr}
			cfg, err := json.Marshal(LLMConfig{
				AgentName: "planner", NotifyWhenDone: true,
				NotifyOrigin: &NotifyOrigin{Origin: origin, SessionID: "session", TelegramChatID: 42},
			})
			must.NoErr(t, err)
			err = NotifyRunDone(context.Background(), host, Run{ID: "run"}, Job{ID: "job", RunnerType: RunnerLLM, RunnerConfig: cfg}, RunSucceeded, RunResult{Response: "done"}, jobspkg.ExitReasonNatural, false, "")
			if !errors.Is(err, wantErr) {
				t.Fatalf("delivery error = %v, want %v", err, wantErr)
			}
			if !strings.Contains(host.message, "Queued job job (planner) succeeded: done") {
				t.Fatalf("notification = %q", host.message)
			}
			if origin == tools.QueueAgentOriginWeb {
				if host.runID != "run" || host.sessionID != "session" || host.info.JobID != "job" || host.info.RunID != "run" || !strings.Contains(host.message, `run_ids ["run"]`) {
					t.Fatalf("web delivery = %+v", host)
				}
			} else if host.chatID != 42 {
				t.Fatalf("Telegram chat = %d, want 42", host.chatID)
			}
		})
	}
}
