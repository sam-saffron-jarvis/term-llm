package aigenerate

import (
	"errors"
	"io"
	"log"
	"net/http"
	"sync/atomic"

	"github.com/term-llm/term-llm/internal/app/serve/wire"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/secrettext"
)

// At most this many generations run at once in a process, so a looping
// extension can't fan out paid requests.
const maxConcurrent = 2

var (
	running     atomic.Int32
	newProvider = NewFastProvider // replaced by tests
)

// Handler serves the owner generation API. Provider details stay in the
// server log; responses carry only generic errors.
func Handler(cfg *config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Request
		if !wire.DecodeOwnerPost(w, r, MaxRequestBytes, &req, "AI generation") {
			return
		}
		if err := req.Validate(); err != nil {
			wire.WriteOpenAIError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if running.Add(1) > maxConcurrent {
			running.Add(-1)
			wire.WriteOpenAIError(w, http.StatusTooManyRequests, "rate_limit", "too many generations are already running")
			return
		}
		defer running.Add(-1)
		if r.Context().Err() != nil {
			return // aborted before starting: never bill
		}
		provider, model, err := newProvider(cfg)
		if err != nil {
			log.Printf("[serve] extension generation unavailable: %s", secrettext.Redact(err.Error()))
			wire.WriteOpenAIError(w, http.StatusServiceUnavailable, "unavailable", ErrUnavailable.Error())
			return
		}
		if closer, ok := provider.(io.Closer); ok {
			defer closer.Close()
		}
		text, err := Generate(r.Context(), provider, req)
		switch {
		case err == nil:
			wire.WriteLiteralJSON(w, Result{Text: text, Model: model})
		case r.Context().Err() != nil:
			// The extension aborted or disconnected; nobody reads a response.
		case errors.Is(err, ErrTimeout):
			wire.WriteOpenAIError(w, http.StatusGatewayTimeout, "timeout", err.Error())
		case errors.Is(err, ErrTruncated):
			wire.WriteOpenAIError(w, http.StatusUnprocessableEntity, "output_truncated", err.Error())
		default:
			log.Printf("[serve] extension generation with %s failed: %s", model, secrettext.Redact(err.Error()))
			wire.WriteOpenAIError(w, http.StatusBadGateway, "generation_failed", ErrFailed.Error())
		}
	}
}
