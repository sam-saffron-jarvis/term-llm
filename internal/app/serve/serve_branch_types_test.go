package serve

import (
	"github.com/term-llm/term-llm/internal/app/serve/branchnotes"
	"github.com/term-llm/term-llm/internal/session"
)

type webBranchTreePoint = branchnotes.BranchTreePoint
type webBranchTreeResponse = branchnotes.TreeResponse
type activeWebBranchRun = branchnotes.ActiveRun

const (
	webBranchSnapshotMaxAttempts  = branchnotes.SnapshotMaxAttempts
	activeWebBranchAnchorSafe     = branchnotes.AnchorSafe
	activeWebBranchAnchorUnstable = branchnotes.AnchorUnstable
	activeWebBranchAnchorInvalid  = branchnotes.AnchorInvalid
)

var errWebBranchSnapshotUnstable = branchnotes.ErrSnapshotUnstable
var activeWebBranchAnchorRowID = branchnotes.ActiveAnchorRowID

func webBranchTreePoints(messages []session.Message) []webBranchTreePoint {
	return branchnotes.BranchTreePoints(messages, 0)
}
func webBranchTreePointsForActiveRun(messages []session.Message, anchor int64) []webBranchTreePoint {
	return branchnotes.BranchTreePoints(messages, anchor)
}

type createSessionBranchResponse struct {
	Session               webSessionEntry `json:"session"`
	ParentSessionID       string          `json:"parent_session_id"`
	ParentTitle           string          `json:"parent_title"`
	ForkAfterMessageID    int64           `json:"fork_after_message_id,omitempty"`
	CopiedAnchorMessageID int64           `json:"copied_anchor_message_id,omitempty"`
	Reused                bool            `json:"reused,omitempty"`
}
