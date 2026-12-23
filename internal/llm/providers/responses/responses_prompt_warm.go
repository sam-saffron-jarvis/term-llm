package responses

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/core/stream"
)

const (
	// warmOutputTokens is the smallest max_output_tokens the API accepts.
	warmOutputTokens = 16
	// maxWarmResponseBytes is far more than a response of that size needs.
	maxWarmResponseBytes = 4 << 20
)

// PromptWarmPolicy says how a backend's prompt cache is kept alive. The zero
// value doesn't.
type PromptWarmPolicy struct {
	Interval time.Duration
	// Prewarm uses prompt_cache_options.prewarm, which generates nothing.
	// Other backends generate up to warmOutputTokens, which are discarded.
	Prewarm bool
}

// offerPromptWarm wraps opened so that the host can repeat the request's prompt
// once it has completed. The repeat is a stateless HTTP request of its own: it
// sends the full input and never touches the WebSocket or the response chain.
// Requests that need a WebSocket or carry recordings aren't offered.
func (c *ResponsesClient) offerPromptWarm(ctx context.Context, opened *Stream, req ResponsesRequest, media bool, started time.Time) {
	capture := core.PromptWarmCapture(ctx)
	if capture == nil || *opened == nil || c.PromptWarm == nil || media || req.video != nil || req.omittedVideo ||
		req.ForceWebSocket || req.Persistent != nil || (req.MultiAgent != nil && req.MultiAgent.Enabled) {
		return
	}
	policy := c.PromptWarm(req.Model)
	if policy.Interval <= 0 {
		return
	}
	auth := ""
	if c.GetAuthHeader != nil {
		auth = c.GetAuthHeader()
	}
	*opened = &promptWarmStream{Stream: *opened, started: started, completed: func(started time.Time, used Usage) {
		capture(core.PromptWarm{Model: req.Model, Started: started, Interval: policy.Interval, Expect: expectedRepeat(used, policy.Prewarm), Send: func(ctx context.Context) (Usage, error) {
			return c.warmPrompt(ctx, req, auth, policy.Prewarm)
		}})
	}}
}

// expectedRepeat treats the whole prompt as cached unless the backend reports
// what it wrote. ChatGPT doesn't, even for a prompt that hits a moment later.
func expectedRepeat(used Usage, prewarm bool) Usage {
	expect := Usage{CachedInputTokens: used.PromptTokens()}
	if used.CacheWriteTokens > 0 {
		expect = Usage{CachedInputTokens: used.CachedInputTokens + used.CacheWriteTokens, InputTokens: used.InputTokens}
	}
	if !prewarm {
		expect.OutputTokens = warmOutputTokens
	}
	return expect
}

// promptWarmStream calls completed after a successful response.
type promptWarmStream struct {
	Stream
	started   time.Time
	completed func(started time.Time, used Usage)
	usage     Usage
	done      bool
}

func (s *promptWarmStream) Recv() (Event, error) {
	event, err := s.Stream.Recv()
	switch {
	case err == io.EOF && s.done && s.completed != nil && s.usage.PromptTokens() >= core.MinPromptWarmTokens:
		s.completed(s.started, s.usage)
		s.completed = nil
	case err != nil:
	case event.Type == core.EventRetry:
		s.started = time.Now()
	case event.Type == EventUsage && event.Use != nil:
		s.usage = *event.Use
	case event.Type == EventDone:
		s.done = true
	}
	return event, err
}

// warmPrompt sends req's prompt once, with the credentials that request used.
func (c *ResponsesClient) warmPrompt(ctx context.Context, req ResponsesRequest, auth string, prewarm bool) (Usage, error) {
	buildFullInput, _ := responsesRequestInputBuilders(req)
	req.Input = buildFullInput()
	req.PreviousResponseID, req.Store, req.Stream = "", boolPtr(false), !prewarm
	if prewarm {
		var options ResponsesPromptCacheOptions
		if req.PromptCacheOptions != nil {
			options = *req.PromptCacheOptions
		}
		options.Prewarm = true
		req.PromptCacheOptions, req.StreamOptions = &options, nil
	} else {
		req.MaxOutputTokens = warmOutputTokens
		if len(req.Tools) > 0 {
			req.ToolChoice = "none"
		}
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Usage{}, fmt.Errorf("marshal cache request: %w", err)
	}
	httpReq, err := c.newHTTPRequest(ctx, body, req, auth)
	if err != nil {
		return Usage{}, err
	}
	client := *c.configuredHTTPClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := c.doConfiguredRequest(&client, httpReq)
	if err != nil {
		return Usage{}, fmt.Errorf("cache request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Usage{}, fmt.Errorf("cache request: status %d", resp.StatusCode)
	}
	reader, limit := io.LimitReader(resp.Body, maxWarmResponseBytes), warmOutputTokens
	var response warmResponse
	if prewarm {
		limit = 0
		err = json.NewDecoder(reader).Decode(&response)
	} else {
		response, err = readWarmStream(reader)
	}
	if err != nil {
		return Usage{}, fmt.Errorf("read cache response: %w", err)
	}
	return response.result(limit)
}

type warmResponse struct {
	Status     string          `json:"status"`
	Usage      *responsesUsage `json:"usage"`
	Incomplete *struct {
		Reason string `json:"reason"`
	} `json:"incomplete_details"`
}

// readWarmStream returns the final response and ignores everything generated.
func readWarmStream(reader io.Reader) (warmResponse, error) {
	decoder := stream.NewDecoder(reader, stream.DecoderOptions{})
	for {
		_, data, err := decoder.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			return warmResponse{}, err
		}
		eventType, err := responsesJSONEventType(data)
		if err != nil {
			return warmResponse{}, err
		}
		switch eventType {
		case "response.completed", "response.incomplete", "response.failed":
			var event struct {
				Response warmResponse `json:"response"`
			}
			err := json.Unmarshal(data, &event)
			event.Response.Status = strings.TrimPrefix(eventType, "response.")
			return event.Response, err
		case "error":
			return warmResponse{}, errors.New("the provider reported an error")
		}
	}
}

// result returns the usage even when the response wasn't the expected one.
func (r warmResponse) result(maxOutput int) (Usage, error) {
	if r.Usage == nil {
		return Usage{}, errors.New("cache response has no usage")
	}
	usage := r.Usage.normalized()
	capped := r.Status == "incomplete" && r.Incomplete != nil && r.Incomplete.Reason == "max_output_tokens"
	if r.Status != "completed" && !capped {
		return usage, fmt.Errorf("cache request ended as %q", r.Status)
	}
	if usage.OutputTokens > maxOutput {
		return usage, fmt.Errorf("cache request generated %d tokens", usage.OutputTokens)
	}
	return usage, nil
}
