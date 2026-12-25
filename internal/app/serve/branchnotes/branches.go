package branchnotes

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/term-llm/term-llm/internal/app/serve/authorship"
	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/session"
)

type webBranchTreePoint = BranchTreePoint

type TreeResponse struct {
	session.BranchTree
	BranchPoints []webBranchTreePoint  `json:"branch_points"`
	PathNotes    *wire.PathNotesStatus `json:"path_notes,omitempty"`
}

type createSessionBranchRequest struct {
	AnchorMessageID int64 `json:"anchor_message_id"`
	// LegacyExpectedRev is accepted and ignored for backward wire compatibility.
	// Deprecated: this Web endpoint identifies an immutable transcript prefix by
	// anchor_message_id; lower-level CreateBranch and /v1/responses retain their
	// distinct full-head compare-and-swap contracts.
	LegacyExpectedRev *int64 `json:"expected_rev,omitempty"`
	IdempotencyKey    string `json:"idempotency_key"`
}

type createSessionBranchResponse struct {
	Session               any    `json:"session"`
	ParentSessionID       string `json:"parent_session_id"`
	ParentTitle           string `json:"parent_title"`
	ForkAfterMessageID    int64  `json:"fork_after_message_id,omitempty"`
	CopiedAnchorMessageID int64  `json:"copied_anchor_message_id,omitempty"`
	Reused                bool   `json:"reused,omitempty"`
}

// ActiveRun is one consistent sample of the source session's active
// run, taken under the run lock.
type ActiveRun struct {
	ResponseID string
	Epoch      int64
	// AnchorRowID is the latest published durable boundary; zero while it is
	// withdrawn after a mid-run rewrite or compaction.
	AnchorRowID int64
	// StartAnchorRowID is the durable boundary published before run output.
	StartAnchorRowID int64
}

func branchableRowPresent(messages []session.Message, rowID int64) bool {
	if rowID <= 0 {
		return false
	}
	for _, message := range messages {
		if message.ID == rowID {
			return session.IsBranchableMessage(message)
		}
	}
	return false
}

// ActiveAnchorRowID returns the last row of messages that the active
// run can no longer change: 0 when no run is active, -1 when nothing is safe.
func ActiveAnchorRowID(messages []session.Message, run ActiveRun) int64 {
	if strings.TrimSpace(run.ResponseID) == "" {
		return 0
	}
	if branchableRowPresent(messages, run.AnchorRowID) {
		return run.AnchorRowID
	}
	// While the published boundary is withdrawn, the boundary that preceded run
	// output still bounds history the run cannot change. Rewrites that alter it
	// delete the row, which fails closed below; message IDs are AUTOINCREMENT,
	// so a deleted ID never returns with different content.
	if branchableRowPresent(messages, run.StartAnchorRowID) {
		return run.StartAnchorRowID
	}
	return -1
}

func pruneActiveWebBranchOutput(messages []session.Message, activeResponseID string, activeAnchorRowID int64) []session.Message {
	return PruneActiveBranchOutput(messages, activeResponseID, activeAnchorRowID)
}

type AnchorStatus uint8

const (
	AnchorSafe AnchorStatus = iota
	AnchorMissing
	AnchorInvalid
	AnchorUnstable
)

func ActiveAnchorSafety(messages []session.Message, run ActiveRun, requestedAnchorRowID int64) AnchorStatus {
	if requestedAnchorRowID == 0 {
		return AnchorSafe
	}
	var requested *session.Message
	for i := range messages {
		if messages[i].ID == requestedAnchorRowID {
			requested = &messages[i]
			break
		}
	}
	if requested == nil {
		return AnchorMissing
	}
	if !session.IsBranchableMessage(*requested) {
		return AnchorInvalid
	}
	activeAnchorRowID := ActiveAnchorRowID(messages, run)
	if activeAnchorRowID <= 0 {
		return AnchorUnstable
	}
	var activeAnchor *session.Message
	for i := range messages {
		if messages[i].ID == activeAnchorRowID {
			activeAnchor = &messages[i]
			break
		}
	}
	if activeAnchor == nil || requested.Sequence > activeAnchor.Sequence {
		return AnchorUnstable
	}
	return AnchorSafe
}

const SnapshotMaxAttempts = 3

var ErrSnapshotUnstable = errors.New("conversation branch snapshot changed while loading")

type ContextSnapshot struct {
	Messages          []session.Message
	ActiveAnchorRowID int64
	Limited           bool
}

func (s *Component) LoadContextSnapshot(ctx context.Context, sessionID string) (ContextSnapshot, error) {
	for attempt := 0; attempt < SnapshotMaxAttempts; attempt++ {
		run := s.host.SampleActiveRun(sessionID)
		messages, err := s.host.Store().GetMessages(ctx, sessionID, 0, 0)
		if err != nil {
			return ContextSnapshot{}, err
		}
		if run != s.host.SampleActiveRun(sessionID) {
			if err := ctx.Err(); err != nil {
				return ContextSnapshot{}, err
			}
			continue
		}
		if run.ResponseID == "" {
			return ContextSnapshot{Messages: messages}, nil
		}
		activeAnchorRowID := ActiveAnchorRowID(messages, run)
		safeMessages := pruneActiveWebBranchOutput(messages, run.ResponseID, activeAnchorRowID)
		return ContextSnapshot{
			Messages:          safeMessages,
			ActiveAnchorRowID: activeAnchorRowID,
			Limited:           len(safeMessages) < len(messages),
		}, nil
	}
	return ContextSnapshot{}, ErrSnapshotUnstable
}

func webBranchTreePointsForActiveRun(messages []session.Message, activeAnchorRowID int64) []webBranchTreePoint {
	return BranchTreePoints(messages, activeAnchorRowID)
}

func (s *Component) HandleSessionTree(w http.ResponseWriter, r *http.Request, sessionID string) {
	if s == nil || s.host.Store() == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session history is unavailable")
		return
	}
	store, ok := s.host.Store().(session.ConversationBranchStore)
	if !ok {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branching is unavailable")
		return
	}
	tree, err := store.GetBranchTree(r.Context(), sessionID)
	switch {
	case errors.Is(err, session.ErrNotFound):
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
	case errors.Is(err, session.ErrBranchingUnsupported):
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branching is unavailable")
	case err != nil:
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to load conversation tree")
	default:
		response := TreeResponse{BranchTree: tree, PathNotes: s.ActivePathNotesStatus(sessionID)}
		if strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_branch_points")), "1") ||
			strings.EqualFold(strings.TrimSpace(r.URL.Query().Get("include_branch_points")), "true") {
			snapshot, snapshotErr := s.LoadContextSnapshot(r.Context(), sessionID)
			switch {
			case errors.Is(snapshotErr, ErrSnapshotUnstable):
				wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branch points are changing; refresh and try again")
				return
			case snapshotErr != nil:
				wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to load conversation branch points")
				return
			}
			response.BranchPoints = webBranchTreePointsForActiveRun(snapshot.Messages, snapshot.ActiveAnchorRowID)
		}
		wire.WriteJSON(w, http.StatusOK, response)
	}
}

func (s *Component) HandleCreateSessionBranch(w http.ResponseWriter, r *http.Request, sourceSessionID string) {
	if s == nil || s.host.Store() == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session history is unavailable")
		return
	}
	branchStore, ok := s.host.Store().(session.ConversationBranchStore)
	if !ok {
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branching is unavailable")
		return
	}
	var req createSessionBranchRequest
	if err := wire.DecodeJSONBody(r, &req); err != nil {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	req.IdempotencyKey = strings.TrimSpace(req.IdempotencyKey)
	if req.IdempotencyKey == "" {
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "idempotency_key is required")
		return
	}
	source, err := s.host.Store().Get(r.Context(), sourceSessionID)
	if err != nil || source == nil {
		wire.WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
		return
	}
	if replayStore, ok := s.host.Store().(session.ConversationBranchReplayStore); ok {
		replay, found, replayErr := replayStore.GetBranchByIdempotencyKey(r.Context(), sourceSessionID, req.IdempotencyKey)
		switch {
		case errors.Is(replayErr, session.ErrBranchingUnsupported):
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branching is unavailable")
			return
		case replayErr != nil:
			wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to resolve conversation branch")
			return
		case found && replay.Session != nil:
			if replay.ForkAfterMessageID != req.AnchorMessageID {
				wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "idempotency key was already used for a different branch point")
				return
			}
			wire.WriteJSON(w, http.StatusOK, createSessionBranchResponse{
				Session:               s.host.SessionEntry(replay.Session, source),
				ParentSessionID:       sourceSessionID,
				ParentTitle:           source.PreferredShortTitle(),
				ForkAfterMessageID:    replay.ForkAfterMessageID,
				CopiedAnchorMessageID: replay.AnchorMessageID,
				Reused:                true,
			})
			return
		}
	}
	activeRun := s.host.SampleActiveRun(sourceSessionID)
	activeSource := activeRun.ResponseID != ""
	unlock := func() {}
	validateActiveAnchor := func() bool {
		messages, ok := s.loadActiveWebBranchMessages(w, r, sourceSessionID, &activeRun)
		if !ok {
			return false
		}
		status := ActiveAnchorSafety(messages, activeRun, req.AnchorMessageID)
		switch status {
		case AnchorMissing:
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "branch source or anchor was not found")
			return false
		case AnchorInvalid:
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "branch anchor is not a durable continuation boundary")
			return false
		case AnchorUnstable:
			wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "branch point is not stable while source work is active")
			return false
		default:
			return true
		}
	}
	if activeSource {
		if !validateActiveAnchor() {
			return
		}
	} else {
		var busy bool
		unlock, busy = s.host.LockSourceRuntime(sourceSessionID)
		if busy {
			// Work may have become active after the initial sample. Prefer its
			// published durable boundary over rejecting an otherwise safe prefix.
			activeRun = s.host.SampleActiveRun(sourceSessionID)
			activeSource = activeRun.ResponseID != ""
			if !activeSource {
				wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "cannot branch while source work is active")
				return
			}
			unlock = func() {}
			if !validateActiveAnchor() {
				return
			}
		}
	}
	defer unlock()
	// This Web API is anchor/prefix-based. LegacyExpectedRev is decoded only for
	// backward wire compatibility and intentionally has no precondition effect:
	// unrelated suffix drift cannot mutate the immutable row-ID prefix. The
	// transaction still resolves and validates that anchor; lower-level callers
	// retain ExpectedRev/ExpectedState compare-and-swap behavior.
	result, err := branchStore.CreateBranch(r.Context(), sourceSessionID, session.CreateBranchOptions{
		CreatedBy:       authorship.ViewerID(r.Context()),
		AnchorMessageID: req.AnchorMessageID,
		IdempotencyKey:  req.IdempotencyKey,
	})
	switch {
	case errors.Is(err, session.ErrBranchConflict):
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation changed in another client; refresh and try again")
	case errors.Is(err, session.ErrBranchIdempotencyConflict):
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "idempotency key was already used for a different branch point")
	case errors.Is(err, session.ErrBranchingUnsupported):
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "conversation branching is unavailable")
	case errors.Is(err, session.ErrNotFound) && activeSource:
		wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "the active branch boundary changed; refresh and try again")
	case errors.Is(err, session.ErrNotFound):
		wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "branch source or anchor was not found")
	case err != nil:
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to create conversation branch")
	case result.Session == nil:
		wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to create conversation branch")
	default:
		if !result.Reused {
			s.host.PublishBranchEvent("session.created", result.Session.ID, sourceSessionID, 0, "branch")
			s.host.PublishBranchEvent("children.changed", result.Session.ID, sourceSessionID, 0, "branch_created")
		}
		wire.WriteJSON(w, http.StatusCreated, createSessionBranchResponse{
			Session:               s.host.SessionEntry(result.Session, source),
			ParentSessionID:       sourceSessionID,
			ParentTitle:           source.PreferredShortTitle(),
			ForkAfterMessageID:    result.ForkAfterMessageID,
			CopiedAnchorMessageID: result.AnchorMessageID,
			Reused:                result.Reused,
		})
	}
}

// loadActiveWebBranchMessages reads the source transcript consistently with
// *run. Boundary movement within the same run is resampled a bounded number of
// times; a different run means the sample no longer describes these rows.
func (s *Component) loadActiveWebBranchMessages(w http.ResponseWriter, r *http.Request, sessionID string, run *ActiveRun) ([]session.Message, bool) {
	for attempt := 0; attempt < SnapshotMaxAttempts; attempt++ {
		messages, err := s.host.Store().GetMessages(r.Context(), sessionID, 0, 0)
		if err != nil {
			wire.WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to validate active conversation branch")
			return nil, false
		}
		current := s.host.SampleActiveRun(sessionID)
		if current == *run {
			return messages, true
		}
		if current.ResponseID != run.ResponseID || current.Epoch != run.Epoch {
			break
		}
		*run = current
	}
	wire.WriteOpenAIError(w, http.StatusConflict, "conflict_error", "the active branch boundary changed; refresh and try again")
	return nil, false
}
