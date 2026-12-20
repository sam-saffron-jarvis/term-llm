package wire

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/session/promptnav"
)

// TranscriptPromptEntry is one wire-encoded visible user prompt summary.
type TranscriptPromptEntry struct {
	ID        int64  `json:"id"`
	Seq       int    `json:"seq"`
	Ordinal   *int64 `json:"ordinal"`
	Snippet   string `json:"snippet"`
	CreatedAt int64  `json:"created_at"`
}

// TranscriptPromptsResponse is the wire envelope for GET /transcript/prompts.
type TranscriptPromptsResponse struct {
	Rev           int64                   `json:"rev"`
	Prompts       []TranscriptPromptEntry `json:"prompts"`
	Total         *int64                  `json:"total"`
	TotalExact    bool                    `json:"total_exact"`
	Omitted       *int64                  `json:"omitted"`
	HasMore       bool                    `json:"has_more"`
	HasMoreBefore bool                    `json:"has_more_before"`
	HasMoreAfter  bool                    `json:"has_more_after"`
	NextBefore    *int64                  `json:"next_before"`
	NextAfter     *int64                  `json:"next_after"`
}

// ParseTranscriptPromptsQuery validates and clamps /transcript/prompts params.
func ParseTranscriptPromptsQuery(r *http.Request) (promptnav.Query, error) {
	values := r.URL.Query()
	var query promptnav.Query

	if rawLimit := strings.TrimSpace(values.Get("limit")); rawLimit != "" {
		limit, err := strconv.Atoi(rawLimit)
		if err != nil || limit <= 0 {
			return query, fmt.Errorf("limit must be a positive integer")
		}
		query.Limit = promptnav.NormalizeLimit(limit)
	} else {
		query.Limit = promptnav.DefaultLimit
	}

	if rawBefore := strings.TrimSpace(values.Get("before")); rawBefore != "" {
		id, err := strconv.ParseInt(rawBefore, 10, 64)
		if err != nil || id <= 0 {
			return query, fmt.Errorf("before must be a positive integer")
		}
		query.BeforeID = id
	}
	if rawAfter := strings.TrimSpace(values.Get("after")); rawAfter != "" {
		id, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || id <= 0 {
			return query, fmt.Errorf("after must be a positive integer")
		}
		query.AfterID = id
	}
	if query.BeforeID > 0 && query.AfterID > 0 {
		return query, fmt.Errorf("before and after cannot be combined")
	}
	return query, nil
}

// EncodeTranscriptPromptsPage converts a promptnav.Page into its wire envelope.
func EncodeTranscriptPromptsPage(page promptnav.Page) TranscriptPromptsResponse {
	prompts := make([]TranscriptPromptEntry, 0, len(page.Prompts))
	for _, item := range page.Prompts {
		prompts = append(prompts, TranscriptPromptEntry{
			ID:        item.ID,
			Seq:       item.Seq,
			Ordinal:   copyInt64Ptr(item.Ordinal),
			Snippet:   item.Snippet,
			CreatedAt: item.CreatedAt.UnixMilli(),
		})
	}
	resp := TranscriptPromptsResponse{
		Rev:           page.Rev,
		Prompts:       prompts,
		Total:         copyInt64Ptr(page.Total),
		TotalExact:    page.TotalExact,
		Omitted:       copyInt64Ptr(page.Omitted),
		HasMore:       page.HasMore,
		HasMoreBefore: page.HasMoreBefore,
		HasMoreAfter:  page.HasMoreAfter,
	}
	if page.NextBefore > 0 {
		v := page.NextBefore
		resp.NextBefore = &v
	}
	if page.NextAfter > 0 {
		v := page.NextAfter
		resp.NextAfter = &v
	}
	return resp
}

func copyInt64Ptr(in *int64) *int64 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

// ParseTranscriptPromptJumpFlag parses the optional prompt=1 query parameter on
// /transcript/bodies. Empty means the standard multi-anchor bodies endpoint.
func ParseTranscriptPromptJumpFlag(raw string) (bool, error) {
	switch strings.TrimSpace(raw) {
	case "", "0", "false":
		return false, nil
	case "1", "true":
		return true, nil
	default:
		return false, fmt.Errorf("invalid prompt flag %q", raw)
	}
}

// ServeTranscriptPromptTurn runs the opt-in GET /transcript/bodies?ids=<id>&prompt=1
// lifecycle without falling back to an unbounded snapshot scan.
func ServeTranscriptPromptTurn(
	w http.ResponseWriter,
	r *http.Request,
	requested []int64,
	read func(int64) (int64, any, error),
	writeOK func(http.ResponseWriter, *http.Request, int64, any),
) {
	if len(requested) != 1 {
		WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "prompt jump requires a single message id")
		return
	}
	rev, payload, err := read(requested[0])
	switch {
	case errors.Is(err, session.ErrTranscriptRevisionUnsupported):
		WriteOpenAIError(w, http.StatusNotImplemented, "not_implemented_error", "bounded prompt jump is unavailable for this store")
	case errors.Is(err, session.ErrNotFound):
		WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
	case errors.Is(err, promptnav.ErrTurnTooLarge):
		WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "turn exceeds bounded prompt jump limit")
	case err != nil:
		WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to get transcript bodies")
	default:
		writeOK(w, r, rev, payload)
	}
}

// ServeTranscriptPrompts runs the GET /transcript/prompts HTTP lifecycle.
func ServeTranscriptPrompts(
	w http.ResponseWriter,
	r *http.Request,
	read func(promptnav.Query) (promptnav.Page, error),
	writeOK func(http.ResponseWriter, *http.Request, int64, any),
) {
	query, err := ParseTranscriptPromptsQuery(r)
	if err != nil {
		WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	page, err := read(query)
	switch {
	case errors.Is(err, session.ErrTranscriptRevisionUnsupported):
		WriteOpenAIError(w, http.StatusNotImplemented, "not_implemented_error", "bounded transcript prompt index is unavailable for this store")
	case errors.Is(err, session.ErrNotFound):
		WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
	case errors.Is(err, promptnav.ErrCursorNotFound):
		WriteOpenAIError(w, http.StatusConflict, "conflict_error", "prompt cursor no longer exists; refresh")
	case err != nil:
		WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to get transcript prompts")
	default:
		writeOK(w, r, page.Rev, EncodeTranscriptPromptsPage(page))
	}
}

// TranscriptRoleCode encodes a transcript row role as one compact ASCII byte.
func TranscriptRoleCode(role string) byte {
	switch role {
	case "user":
		return 'u'
	case "assistant":
		return 'a'
	case "tool":
		return 't'
	case "event":
		return 'e'
	default:
		return '?'
	}
}

// ParseTranscriptBodyAnchors parses and validates the comma-separated ids query
// parameter for /transcript/bodies.
func ParseTranscriptBodyAnchors(raw string, maxQueryBytes, maxAnchors int) ([]int64, error) {
	if len(raw) > maxQueryBytes {
		return nil, fmt.Errorf("transcript bodies query is too long")
	}
	parts := strings.Split(strings.TrimSpace(raw), ",")
	seen := make(map[int64]struct{}, len(parts))
	anchors := make([]int64, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("invalid transcript body anchor %q", part)
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		anchors = append(anchors, id)
		if len(anchors) > maxAnchors {
			return nil, fmt.Errorf("transcript bodies request exceeds %d turn anchors", maxAnchors)
		}
	}
	if len(anchors) == 0 {
		return nil, fmt.Errorf("ids is required")
	}
	return anchors, nil
}

// ParseTranscriptWindowQuery validates and clamps GET /transcript/window params.
func ParseTranscriptWindowQuery(r *http.Request) (promptnav.WindowQuery, error) {
	values := r.URL.Query()
	var query promptnav.WindowQuery
	modes := 0

	if rawAnchor := strings.TrimSpace(values.Get("anchor")); rawAnchor != "" {
		id, err := strconv.ParseInt(rawAnchor, 10, 64)
		if err != nil || id <= 0 {
			return query, fmt.Errorf("anchor must be a positive integer")
		}
		query.AnchorID = id
		modes++
	}
	if rawBefore := strings.TrimSpace(values.Get("before")); rawBefore != "" {
		id, err := strconv.ParseInt(rawBefore, 10, 64)
		if err != nil || id <= 0 {
			return query, fmt.Errorf("before must be a positive integer")
		}
		query.BeforeID = id
		modes++
	}
	if rawAfter := strings.TrimSpace(values.Get("after")); rawAfter != "" {
		id, err := strconv.ParseInt(rawAfter, 10, 64)
		if err != nil || id <= 0 {
			return query, fmt.Errorf("after must be a positive integer")
		}
		query.AfterID = id
		modes++
	}
	if modes != 1 {
		return query, fmt.Errorf("exactly one of anchor, before, or after is required")
	}

	if query.AnchorID > 0 {
		if strings.TrimSpace(values.Get("turns")) != "" {
			return query, fmt.Errorf("turns cannot be combined with anchor")
		}
		query.BeforeTurns = promptnav.DefaultWindowBeforeTurns
		query.AfterTurns = promptnav.DefaultWindowAfterTurns
		if raw := strings.TrimSpace(values.Get("before_turns")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				return query, fmt.Errorf("before_turns must be a non-negative integer")
			}
			query.BeforeTurns = promptnav.ClampWindowAnchorTurns(n)
		}
		if raw := strings.TrimSpace(values.Get("after_turns")); raw != "" {
			n, err := strconv.Atoi(raw)
			if err != nil || n < 0 {
				return query, fmt.Errorf("after_turns must be a non-negative integer")
			}
			query.AfterTurns = promptnav.ClampWindowAnchorTurns(n)
		}
		return query, nil
	}

	if strings.TrimSpace(values.Get("before_turns")) != "" || strings.TrimSpace(values.Get("after_turns")) != "" {
		return query, fmt.Errorf("before_turns and after_turns require anchor")
	}
	query.Turns = promptnav.DefaultWindowStepTurns
	if raw := strings.TrimSpace(values.Get("turns")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n <= 0 {
			return query, fmt.Errorf("turns must be a positive integer")
		}
		query.Turns = promptnav.NormalizeWindowStepTurns(n)
	}
	return query, nil
}

// TranscriptWindowResponse is the wire envelope for GET /transcript/window.
type TranscriptWindowResponse struct {
	Rev           int64  `json:"rev"`
	Messages      any    `json:"messages"`
	HasMoreBefore bool   `json:"has_more_before"`
	HasMoreAfter  bool   `json:"has_more_after"`
	NextBefore    *int64 `json:"next_before"`
	NextAfter     *int64 `json:"next_after"`
}

// EncodeTranscriptWindowResponse wraps window metadata and encoded messages for JSON output.
func EncodeTranscriptWindowResponse(meta promptnav.WindowMeta, messages any) TranscriptWindowResponse {
	resp := TranscriptWindowResponse{
		Rev:           meta.Rev,
		Messages:      messages,
		HasMoreBefore: meta.HasMoreBefore,
		HasMoreAfter:  meta.HasMoreAfter,
	}
	if meta.NextBefore > 0 {
		v := meta.NextBefore
		resp.NextBefore = &v
	}
	if meta.NextAfter > 0 {
		v := meta.NextAfter
		resp.NextAfter = &v
	}
	return resp
}

// TranscriptRowsResponse is the compact columnar index payload for GET /transcript.
type TranscriptRowsResponse struct {
	Seqs                     []int             `json:"seqs"`
	IDs                      []int64           `json:"ids"`
	Roles                    string            `json:"roles"`
	Flags                    []int             `json:"flags"`
	ResponseIDs              []string          `json:"response_ids"`
	AssistantSegmentOrdinals []int             `json:"assistant_segment_ordinals"`
	ClientMessageIDs         map[string]string `json:"client_message_ids,omitempty"`
}

// TranscriptRowsFromSnapshot converts a durable transcript snapshot into columnar rows.
func TranscriptRowsFromSnapshot(snapshot session.TranscriptSnapshot) TranscriptRowsResponse {
	rows := TranscriptRowsResponse{
		Seqs:                     make([]int, 0, len(snapshot.Items)),
		IDs:                      make([]int64, 0, len(snapshot.Items)),
		Flags:                    make([]int, 0, len(snapshot.Items)),
		ResponseIDs:              make([]string, 0, len(snapshot.Items)),
		AssistantSegmentOrdinals: make([]int, 0, len(snapshot.Items)),
		ClientMessageIDs:         make(map[string]string),
	}
	var roles strings.Builder
	roles.Grow(len(snapshot.Items))
	for ordinal, item := range snapshot.Items {
		rows.Seqs = append(rows.Seqs, item.Seq)
		rows.IDs = append(rows.IDs, item.ID)
		rows.Flags = append(rows.Flags, int(item.Flags))
		rows.ResponseIDs = append(rows.ResponseIDs, item.ResponseID)
		rows.AssistantSegmentOrdinals = append(rows.AssistantSegmentOrdinals, item.AssistantSegmentOrdinal)
		if item.Role == "user" && item.ClientMessageID != "" {
			rows.ClientMessageIDs[strconv.Itoa(ordinal)] = item.ClientMessageID
		}
		roles.WriteByte(TranscriptRoleCode(item.Role))
	}
	rows.Roles = roles.String()
	return rows
}

// ServeTranscriptWindow runs the GET /transcript/window HTTP lifecycle.
func ServeTranscriptWindow(
	w http.ResponseWriter,
	r *http.Request,
	read func(promptnav.WindowQuery) (promptnav.WindowMeta, any, error),
	writeOK func(http.ResponseWriter, *http.Request, int64, any),
) {
	query, err := ParseTranscriptWindowQuery(r)
	if err != nil {
		WriteOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}
	meta, payload, err := read(query)
	switch {
	case errors.Is(err, session.ErrTranscriptRevisionUnsupported):
		WriteOpenAIError(w, http.StatusNotImplemented, "not_implemented_error", "bounded transcript window is unavailable for this store")
	case errors.Is(err, session.ErrNotFound):
		WriteOpenAIError(w, http.StatusNotFound, "not_found_error", "session not found")
	case errors.Is(err, promptnav.ErrCursorNotFound):
		WriteOpenAIError(w, http.StatusConflict, "conflict_error", "transcript window cursor no longer exists; refresh")
	case errors.Is(err, promptnav.ErrTurnTooLarge):
		WriteOpenAIError(w, http.StatusRequestEntityTooLarge, "invalid_request_error", "turn exceeds bounded transcript window limit")
	case err != nil:
		WriteOpenAIError(w, http.StatusInternalServerError, "server_error", "failed to get transcript window")
	default:
		writeOK(w, r, meta.Rev, payload)
	}
}
