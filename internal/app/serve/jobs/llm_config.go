package jobs

import (
	"strings"

	"github.com/term-llm/term-llm/internal/modelpolicy"
	runpkg "github.com/term-llm/term-llm/internal/run"
	"github.com/term-llm/term-llm/internal/session"
)

type NotifyOrigin struct {
	Origin         string `json:"origin,omitempty"`
	SessionID      string `json:"session_id,omitempty"`
	TelegramChatID int64  `json:"telegram_chat_id,omitempty"`
}

type LLMConfig struct {
	AgentName      string              `json:"agent_name"`
	ModelPolicy    *modelpolicy.Policy `json:"model_policy,omitempty"`
	ParentModel    *runpkg.ParentModel `json:"parent_model,omitempty"`
	Instructions   string              `json:"instructions"`
	Progressive    bool                `json:"progressive,omitempty"`
	StopWhen       string              `json:"stop_when,omitempty"`
	ContinueWith   string              `json:"continue_with,omitempty"`
	PersistSession *bool               `json:"persist_session,omitempty"`
	SessionID      string              `json:"session_id,omitempty"`
	SessionName    string              `json:"session_name,omitempty"`
	NotifyWhenDone bool                `json:"notify_when_done,omitempty"`
	NotifyOrigin   *NotifyOrigin       `json:"notify_origin,omitempty"`

	// cwd is REQUIRED: it roots this run's file/shell tools at a directory so a
	// job never silently inherits the jobs server's process working directory.
	// It is NOT an os.Chdir — the server runs many runs concurrently in one process.
	Cwd string `json:"cwd"`

	// Ask-compatible execution overrides. All optional; omitting a field preserves
	// the previous behavior (it falls back to the serve-level flag / agent / config).
	Provider        string   `json:"provider,omitempty"`          // e.g. "chatgpt" or "chatgpt:gpt-5.5-xhigh"
	Model           string   `json:"model,omitempty"`             // model override (alt to provider:model)
	ReadDir         []string `json:"read_dir,omitempty"`          // additional read roots
	WriteDir        []string `json:"write_dir,omitempty"`         // additional write roots
	Tools           string   `json:"tools,omitempty"`             // tool set override ("all" or csv)
	MaxTurns        int      `json:"max_turns,omitempty"`         // agentic turn cap
	MaxOutputTokens int      `json:"max_output_tokens,omitempty"` // 0 = provider default
	Search          bool     `json:"search,omitempty"`
	SystemMessage   string   `json:"system_message,omitempty"`
	Skills          string   `json:"skills,omitempty"`
}

func (c LLMConfig) SessionPersistenceEnabled() bool {
	if c.PersistSession == nil {
		return true
	}
	return *c.PersistSession
}

func (c LLMConfig) EffectiveSessionID() string {
	if id := strings.TrimSpace(c.SessionID); id != "" {
		return id
	}
	return session.NewID()
}
