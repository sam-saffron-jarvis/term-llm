package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const legacyReadBudget = 1 << 20 // preserve the session Activity transport budget

var ErrReadNotFound = errors.New("jobs record not found")
var errReadTooLarge = errors.New("jobs response is too large")

var errUnsupportedEndpoint = errors.New("jobs server does not support this endpoint")

// Legacy servers return a plain 404 for an unknown subroute. Only a structured
// not_found from a supporting server identifies a missing job. Do not echo
// backend messages or probe another endpoint after a mutation.
func endpointError(response *http.Response) error {
	switch response.StatusCode {
	case http.StatusNotImplemented, http.StatusMethodNotAllowed:
		return errUnsupportedEndpoint
	case http.StatusNotFound:
		// Distinguish a missing record from an absent route below.
	default:
		return readStatusError(response.StatusCode)
	}
	var envelope struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	data, err := io.ReadAll(io.LimitReader(response.Body, 4097))
	if err != nil || len(data) > 4096 {
		return errors.New("invalid jobs server error response")
	}
	if json.Unmarshal(data, &envelope) == nil && envelope.Error.Type == "not_found" {
		return ErrReadNotFound
	}
	return errUnsupportedEndpoint
}

type readStatusError int

func (e readStatusError) Error() string { return fmt.Sprintf("jobs server returned status %d", e) }

func recordReadError(err error) error {
	var status readStatusError
	if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &status) && status == http.StatusNotFound) {
		return ErrReadNotFound
	}
	return err
}

// Reader reads the owned scheduler or an explicitly configured jobs server.
// Callers must authorize and scope their reads; the reader grants no access.
// Unlike the tools client, it never guesses a localhost server.
type Reader struct {
	local   *Manager
	baseURL string
	token   string
}

func NewReader(local *Manager, server string) *Reader {
	if local != nil {
		return &Reader{local: local}
	}
	if server == "" {
		server = os.Getenv("TERM_LLM_JOBS_SERVER")
	}
	base := ServerURL(server)
	if base == "" {
		return nil
	}
	return &Reader{baseURL: base, token: strings.TrimSpace(os.Getenv("TERM_LLM_JOBS_TOKEN"))}
}

// ServerURL normalizes a Jobs API base including its mount, or returns an
// empty string for an invalid endpoint. Credentials belong in the environment.
func ServerURL(raw string) string {
	base := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(base)
	if err != nil || parsed.Hostname() == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || strings.Contains(base, "#") {
		return ""
	}
	return base
}

func (s *Reader) Local() bool { return s.local != nil }

var jobsReadClient = &http.Client{
	Timeout: 2 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

func (s *Reader) getJSON(ctx context.Context, path string, budget int64, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.baseURL+path, nil)
	if err != nil {
		return err
	}
	return s.doJSON(req, budget, out)
}

func (s *Reader) doJSON(req *http.Request, budget int64, out any) error {
	if s.token != "" {
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	response, err := jobsReadClient.Do(req)
	if err != nil {
		return fmt.Errorf("read jobs server: %w", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		switch out.(type) {
		case *InspectorDefinition, *controlReceipt:
			return endpointError(response)
		}
		return readStatusError(response.StatusCode)
	}
	if response.ContentLength > budget {
		return errReadTooLarge
	}
	body := &io.LimitedReader{R: response.Body, N: budget + 1}
	decoder := json.NewDecoder(body)
	err = decoder.Decode(out)
	if err == nil && decoder.Decode(&struct{}{}) != io.EOF {
		err = errors.New("jobs response must contain a single JSON value")
	}
	if body.N == 0 {
		return errReadTooLarge
	}
	return err
}

func (s *Reader) ReadRun(ctx context.Context, id string, summary bool) (Run, error) {
	if s.Local() {
		var run Run
		var err error
		if summary {
			run, err = s.local.GetRunSummary(id)
		} else {
			run, err = s.local.GetRun(id)
		}
		return run, recordReadError(err)
	}
	path := "/v2/runs/" + url.PathEscape(id)
	if summary {
		path += "?summary=true"
	}
	var run Run
	err := s.getJSON(ctx, path, legacyReadBudget, &run)
	return run, recordReadError(err)
}

type readPage[T any] struct {
	Data  []T  `json:"data"`
	Total *int `json:"total"`
}

func readRemotePage[T any](ctx context.Context, s *Reader, path string, budget int64, limit int) ([]T, int, error) {
	var page readPage[T]
	if err := s.getJSON(ctx, path, budget, &page); err != nil {
		return nil, 0, err
	}
	if page.Total == nil || *page.Total < len(page.Data) || len(page.Data) > limit {
		return nil, 0, errors.New("invalid jobs page")
	}
	if page.Data == nil {
		page.Data = []T{}
	}
	return page.Data, *page.Total, nil
}

func pageQuery(limit, offset int) string {
	return "limit=" + strconv.Itoa(limit) + "&offset=" + strconv.Itoa(offset)
}

func (s *Reader) RunSummaries(ctx context.Context, jobID string, limit, offset int) ([]Run, int, error) {
	if s.Local() {
		return s.local.ListRunSummaries(jobID, limit, offset)
	}
	// Preserve the legacy shape used by session Activity.
	path := "/v2/runs?summary=true&" + pageQuery(limit, offset) + "&job_id=" + url.QueryEscape(jobID)
	var page struct {
		Data  []Run `json:"data"`
		Total int   `json:"total"`
	}
	err := s.getJSON(ctx, path, legacyReadBudget, &page)
	return page.Data, page.Total, err
}

// ValidReadID admits an exact scheduler ID, never a path or query fragment.
func ValidReadID(id string) bool {
	if len(id) == 0 || len(id) > 160 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}
