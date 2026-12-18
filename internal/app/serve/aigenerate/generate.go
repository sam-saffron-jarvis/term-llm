package aigenerate

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
)

const (
	maxInstructionBytes    = 32 << 10
	maxInputBytes          = 256 << 10
	defaultMaxOutputTokens = 2048
	maxOutputTokens        = 8192
	maxOutputBytes         = 256 << 10
	// MaxRequestBytes bounds the JSON body, allowing for escaping.
	MaxRequestBytes = 2 * (maxInstructionBytes + maxInputBytes)
	timeout         = 2 * time.Minute
)

var (
	ErrInvalid     = errors.New("invalid generation request")
	ErrUnavailable = errors.New("no fast model is available")
	ErrTimeout     = errors.New("generation timed out")
	ErrFailed      = errors.New("generation failed")
	ErrTruncated   = errors.New("generation stopped at the output limit; raise maxOutputTokens or shorten the task")
)

// Request is a one-shot text task. Model may be omitted or "fast", the
// configured fast model of the default provider; other models are
// deliberately not selectable.
type Request struct {
	Model           string `json:"model"`
	Instructions    string `json:"instructions"`
	Input           string `json:"input"`
	MaxOutputTokens int    `json:"maxOutputTokens"`
}

// Result is the generated text and the "provider:model" that produced it.
type Result struct {
	Text  string `json:"text"`
	Model string `json:"model"`
}

// Validate applies defaults and bounds.
func (r *Request) Validate() error {
	switch {
	case r.Model != "" && r.Model != "fast":
		return fmt.Errorf(`%w: model must be "fast"`, ErrInvalid)
	case strings.TrimSpace(r.Instructions) == "" || strings.TrimSpace(r.Input) == "":
		return fmt.Errorf("%w: instructions and input are required", ErrInvalid)
	case len(r.Instructions) > maxInstructionBytes || len(r.Input) > maxInputBytes:
		return fmt.Errorf("%w: instructions are limited to %d KiB and input to %d KiB", ErrInvalid, maxInstructionBytes>>10, maxInputBytes>>10)
	case r.MaxOutputTokens < 0 || r.MaxOutputTokens > maxOutputTokens:
		return fmt.Errorf("%w: maxOutputTokens must be 1–%d", ErrInvalid, maxOutputTokens)
	}
	if r.MaxOutputTokens == 0 {
		r.MaxOutputTokens = defaultMaxOutputTokens
	}
	return nil
}

// NewFastProvider resolves the fast model with the usual credential and
// allowed-model checks, without the retry wrapper. It never substitutes the
// provider's normal (potentially expensive) model.
func NewFastProvider(cfg *config.Config) (core.Provider, string, error) {
	if cfg == nil {
		return nil, "", ErrUnavailable
	}
	target, model, ok := llm.ResolveFastTarget(cfg, cfg.DefaultProvider)
	if !ok {
		return nil, "", ErrUnavailable
	}
	provider, err := llm.NewProviderByNameNoRetry(cfg, target, model)
	if err != nil {
		return nil, "", fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	return provider, target + ":" + model, nil
}

// Generate runs one ephemeral turn without tools, search, session or history.
// Output-limit errors become ErrTruncated; other provider errors are wrapped
// in ErrFailed, and callers shouldn't reveal them. A provider-side
// cancellation while ctx is live is also a failure.
func Generate(ctx context.Context, provider core.Provider, req Request) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	text, err := stream(ctx, provider, req)
	switch {
	case err == nil, errors.Is(err, ErrTruncated):
		return text, err
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", ErrTimeout
	case ctx.Err() != nil:
		return "", ctx.Err()
	case outputLimited(err):
		return "", ErrTruncated
	default:
		return "", fmt.Errorf("%w: %w", ErrFailed, err)
	}
}

// outputLimited recognizes providers that report an exhausted output budget
// as a typed stream error rather than a Done termination reason.
func outputLimited(err error) bool {
	var incomplete *corestream.ResponsesIncompleteError
	var limit *opencompat.OutputLimitError
	return errors.As(err, &incomplete) && truncated(incomplete.Reason) || errors.As(err, &limit)
}

func stream(ctx context.Context, provider core.Provider, req Request) (string, error) {
	events, err := provider.Stream(ctx, core.Request{
		Ephemeral:       true,
		Messages:        []core.Message{core.SystemText(req.Instructions), core.UserText(req.Input)},
		MaxTurns:        1,
		MaxOutputTokens: req.MaxOutputTokens,
	})
	if err != nil {
		return "", err
	}
	defer events.Close()
	var text strings.Builder
	for {
		event, err := events.Recv()
		if err == io.EOF {
			return text.String(), nil
		}
		if err != nil {
			return "", err
		}
		switch event.Type {
		case core.EventTextDelta:
			if text.Len()+len(event.Text) > maxOutputBytes {
				return "", fmt.Errorf("output exceeds %d KiB", maxOutputBytes>>10)
			}
			text.WriteString(event.Text)
		case core.EventAttemptDiscard:
			text.Reset()
		case core.EventDone:
			if truncated(event.TerminationReason) {
				return "", ErrTruncated
			}
		case core.EventToolCall, core.EventToolExecStart, core.EventToolExecEnd, core.EventToolActivity,
			core.EventDiscoveryCall, core.EventDiscoveryOutput, core.EventImageGenerated:
			return "", fmt.Errorf("provider attempted to use a tool (%s)", event.Type)
		case core.EventError:
			if event.Err != nil {
				return "", event.Err
			}
			return "", errors.New("provider returned an error event")
		}
	}
}

// truncated recognizes finish reasons that report an output limit, in the
// spellings providers use (OpenAI, Anthropic, Gemini, Responses).
func truncated(reason string) bool {
	reason = strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(reason)))
	reason = strings.TrimPrefix(strings.TrimPrefix(reason, "response."), "finish_reason_")
	switch reason {
	case "length", "model_length", "max_length", "max_tokens", "max_output_tokens", "max_completion_tokens", "incomplete", "truncated":
		return true
	}
	return false
}
