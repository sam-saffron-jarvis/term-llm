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
