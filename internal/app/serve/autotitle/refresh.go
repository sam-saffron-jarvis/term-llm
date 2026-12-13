package autotitle

import (
	"context"
	"errors"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/sessiontitle"
)

type Request struct {
	ResponseID string `json:"response_id"`
	Agent      string `json:"agent"`
	ProjectID  string `json:"project_id"`
}

// No read/modify/Update fallback for stores without a conditional title write.
type refreshStore interface {
	TitleRefreshMessages(context.Context, *session.Session, string) ([]session.Message, error)
	RefreshGeneratedTitle(context.Context, *session.Session, string, string, string, int) (bool, error)
}

// Refresh never holds the session operation lock during provider work.
func (g *Group) Refresh(parent context.Context, store session.Store, id string, req Request,
	provider func(*session.Session) (core.Provider, error), lock func(string) (func(), error),
) (bool, error) {
	if logger, ok := store.(*session.LoggingStore); ok {
		store = logger.Store
	}
	titles, ok := store.(refreshStore)
	if !ok || req.ResponseID == "" {
		return false, nil
	}
	ctx, done := g.begin(parent, id, req.ResponseID)
	if done == nil {
		return false, nil
	}
	defer done()
	sess, err := store.Get(ctx, id)
	if err != nil || sess == nil || sess.Name != "" || sess.TitleSource != session.TitleSourceGenerated ||
		sess.Agent != req.Agent || sess.ProjectID != req.ProjectID {
		return false, err
	}
	rows, err := titles.TitleRefreshMessages(ctx, sess, req.ResponseID)
	if err != nil {
		return false, err
	}
	prompts, answer, basis := appruntime.RecentTitleExchange(rows)
	if answer == "" {
		return false, nil
	}
	release := g.Acquire(ctx, id, basis, req.ResponseID)
	if release == nil {
		return false, nil
	}
	defer release()
	model, err := provider(sess)
	if err != nil || model == nil {
		return false, err
	}
	candidate, err := sessiontitle.GenerateRecent(ctx, model, prompts, answer)
	if errors.Is(err, sessiontitle.ErrRejected) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	unlock, err := lock(id)
	if err != nil {
		return false, nil
	}
	defer unlock()
	return titles.RefreshGeneratedTitle(ctx, sess, req.ResponseID, candidate.ShortTitle, candidate.LongTitle, basis)
}
