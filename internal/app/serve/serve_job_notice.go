package serve

import (
	"context"
	"errors"
	"time"

	"github.com/term-llm/term-llm/internal/app/serve/jobnotice"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/session"
)

// appendJobNoticePart adds the single part the web UI renders as a job card.
func appendJobNoticePart(entry *sessionMessageEntry, msg *session.Message, info *core.JobNotificationProvenance) {
	notice := *info
	text := core.MessageText(core.Message{Role: msg.Role, Parts: msg.Parts})
	entry.Parts = append(entry.Parts, sessionMessagePartEntry{Type: "job_notification", Text: text, JobNotification: &notice})
}

// saveJobNotices adds notices to the chat, where the model reads them on its
// next turn. During a run or a compaction they are only held: it calls this
// when it ends.
func (rt *serveRuntime) saveJobNotices(added ...jobnotice.Notice) error {
	return rt.jobNotices.Save(func() func() {
		for !rt.mu.TryLock() {
			if rt.hasActiveRun() || rt.compacting.Load() {
				return nil
			}
			time.Sleep(5 * time.Millisecond) // Everything else is quick.
		}
		return rt.mu.Unlock
	}, rt.saveJobNotice, added...)
}

func (rt *serveRuntime) saveJobNotice(notice jobnotice.Notice) (hold bool, err error) {
	if rt.engine != nil {
		// A notice that a run has used is already in the chat.
		if status, known := rt.engine.SteeringIdentityStatus(notice.Message.ClientMessageID); known {
			return status != engine.SteeringQueueCommitted, nil
		}
	}
	if rt.jobNotices.Suspended.Load() {
		return true, nil
	}
	if rt.store == nil {
		rt.history = append(rt.history, notice.Message)
	} else if err = notice.Save(context.Background(), rt.store); err == nil {
		rt.appendStoredHistory(notice.Message)
	}
	return false, err
}

// releaseRun frees the runtime after a run.
func (rt *serveRuntime) releaseRun(runErr error) {
	var suspended *engine.SuspendedError
	rt.jobNotices.Suspended.Store(errors.As(runErr, &suspended))
	rt.mu.Unlock()
	_ = rt.saveJobNotices()
}

// endSuspension saves the held notices if a suspended run can't resume.
func (rt *serveRuntime) endSuspension() {
	if rt.jobNotices.Suspended.Swap(false) {
		_ = rt.saveJobNotices()
	}
}
