package ask

import (
	"context"
	"fmt"
	"time"

	"github.com/term-llm/term-llm/internal/agents"
	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	runapproval "github.com/term-llm/term-llm/internal/app/runtime/approval"
	appserve "github.com/term-llm/term-llm/internal/app/serve"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/tools"
)

type preparedAskConversation struct {
	session       *session.Session
	sessionID     string
	settings      appserve.SessionSettings
	messages      []core.Message
	instructions  string
	persistPrompt bool // save instructions ahead of a new history
	startedAt     time.Time
}

// prepareAskConversation establishes/refreshes durable session inputs and then
// projects system, active history, grounding, and the new user message in order.
func prepareAskConversation(ctx context.Context, selected appruntime.ModelSelection, provider core.Provider, agent *agents.Agent, store session.Store, sess *session.Session, sessionID string, resuming, forcePrompt bool, settings appserve.SessionSettings, durableMCP string, ticket *appserve.SessionInputTicket, userMessage core.Message, approval tools.ApprovalMode, origin session.SessionOrigin) (preparedAskConversation, error) {
	if !resuming && store != nil {
		if sessionID == "" {
			sessionID = session.NewID()
		}
		model := selected.Model
		// For CLI-managed context, a blank default selector is an identity;
		// the provider display name may instead suggest an explicit model.
		if model == "" && !provider.Capabilities().ManagesOwnContext {
			model = appruntime.ExtractModelFromProviderName(provider.Name())
		}
		agentName := ""
		if agent != nil {
			agentName = agents.Reference(agent)
		}
		now := time.Now()
		sess = &session.Session{ID: sessionID, Provider: provider.Name(), ProviderKey: selected.Provider, Model: model, Mode: session.ModeAsk, Origin: origin, Agent: agentName, CreatedAt: now, UpdatedAt: now, Search: settings.Search, Tools: settings.Tools, MCP: durableMCP, ApprovalMode: runapproval.ForColdPersistence(approval), Status: session.StatusActive}
		sess.CWD = settings.PrimaryWorkspace
		_ = store.Create(ctx, sess)
	}
	if ticket != nil {
		if ticket.Owner() {
			refresher, _ := session.AsSessionInputRefresher(store)
			binding := session.NormalizePromptWindowBinding(sess.Agent, settings.BaseDir)
			refreshCtx := session.WithPromptWindowRefreshCommit(ctx, binding, forcePrompt)
			refreshed, err := refresher.RefreshSessionInputs(refreshCtx, sess.ID, settings.SystemPrompt, settings.Tools, appserve.EqualSessionTools)
			if err != nil {
				return preparedAskConversation{}, err
			}
			if refreshed.Prompt != settings.SystemPrompt {
				settings.SystemPrompt = refreshed.Prompt
			}
			settings.Tools = refreshed.Tools
		}
		sess.Tools = settings.Tools
	}
	if !resuming && sess != nil {
		appserve.RegisterOwnedSessionInputs(store, sess, appserve.SessionInputSelection{BasePrompt: settings.SystemPrompt, Prompt: settings.SystemPrompt, Tools: settings.Tools, PromptFrozen: true})
	}
	var history []core.Message
	if resuming {
		rows, err := session.LoadActiveMessages(ctx, store, sess)
		if err != nil && ticket != nil {
			return preparedAskConversation{}, fmt.Errorf("load refreshed session history: %w", err)
		} else if err == nil {
			history = session.LLMActiveMessages(rows, 0, "")
		}
	}
	if ticket != nil {
		if ticket.Owner() {
			ticket.Finish(appserve.SessionInputSelection{BasePrompt: settings.SystemPrompt, Prompt: settings.SystemPrompt, Tools: settings.Tools, PromptFrozen: true})
		}
		history = session.ProjectSelectedSessionPrompt(history, settings.SystemPrompt)
	}
	instructions := settings.SystemPrompt
	messages := make([]core.Message, 0, len(history)+3)
	if instructions != "" && (len(history) == 0 || history[0].Role != core.RoleSystem) {
		messages = append(messages, core.SystemText(instructions))
	}
	messages = append(messages, history...)
	var started time.Time
	if !resuming && settings.TimeGrounding {
		started = time.Now()
		messages = llm.InsertConversationStart(messages, []core.Message{llm.ConversationStartMessage(started)})
	}
	messages = append(messages, userMessage)
	if sess != nil {
		sessionID = sess.ID
	}
	return preparedAskConversation{session: sess, sessionID: sessionID, settings: settings, messages: messages, instructions: instructions, persistPrompt: len(history) == 0, startedAt: started}, nil
}
