package jobnotice

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/session"
)

// Notice tells the model of a chat that a job has ended.
type Notice struct {
	SessionID string
	Message   core.Message
}

// New returns the notice for one run of a job. If info has the job's ID, the web
// UI shows it as a job card instead of a message the user typed.
func New(runID, sessionID, text string, info core.JobNotificationProvenance) Notice {
	message := core.UserText(text)
	if info.JobID != "" {
		message = core.JobNotificationText(text, info)
	}
	// Without an ID, the next message would replace a notice nobody answered.
	message.ClientMessageID = "job_notify_" + strings.TrimSpace(runID)
	return Notice{sessionID, message}
}

// Provenance returns the job behind a saved notice.
func Provenance(msg *session.Message) (*core.JobNotificationProvenance, bool) {
	if msg.Role != core.RoleUser {
		return nil, false
	}
	return core.JobNotificationOf(msg.Parts)
}

// Save appends the notice to its stored chat, if there is one.
func (n Notice) Save(ctx context.Context, store session.Store) error {
	if store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	sess, err := store.Get(ctx, n.SessionID)
	if err == nil && sess != nil {
		err = store.AddMessage(ctx, n.SessionID, session.NewMessage(n.SessionID, n.Message, -1))
	}
	if err != nil {
		log.Printf("[serve] job notice for %s: %v", n.SessionID, err)
		return fmt.Errorf("save job notice: %w", err)
	}
	if sess != nil {
		_ = store.SetCurrent(ctx, n.SessionID)
	}
	return nil
}

// Queue holds the notices that a loaded chat can't take yet.
type Queue struct {
	mu   sync.Mutex
	held []Notice
	// Suspended is set while a run waits for a server reload. Some of its tool
	// calls may have no result yet, and providers reject a message before those.
	Suspended atomic.Bool
}

// Save passes the held notices and the added ones to save, which returns true
// to have one held for longer. lock returns nil if a run or a compaction has the
// chat. All notices are held then, and it has to call Save when it ends.
func (q *Queue) Save(lock func() (unlock func()), save func(Notice) (hold bool, err error), added ...Notice) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.held = append(q.held, added...)
	if len(q.held) == 0 {
		return nil
	}
	unlock := lock()
	if unlock == nil {
		return nil
	}
	defer unlock()
	var errs []error
	q.held = slices.DeleteFunc(q.held, func(notice Notice) bool {
		hold, err := save(notice)
		errs = append(errs, err)
		return !hold
	})
	return errors.Join(errs...)
}

// Held returns the notices that a server reload has to hand over.
func (q *Queue) Held() []Notice {
	q.mu.Lock()
	defer q.mu.Unlock()
	return slices.Clone(q.held)
}
