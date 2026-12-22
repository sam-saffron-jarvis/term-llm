// Package cachewarm keeps a prompt cached while the agent waits for its own tools.
package cachewarm

import (
	"cmp"
	"context"
	"sync"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/usagelog"
	"github.com/term-llm/term-llm/internal/runtimeoutput"
)

// Providers drop a prompt cache a few minutes after its last use, so a slow
// build or a wait for a sub-agent makes the next request pay for the whole
// conversation again. While tools block a turn, the turn's prompt is repeated
// shortly before its cache would expire. Nothing is sent once the tools return,
// while a person is being asked something, or after the first cache miss.
const (
	// defaultMaxRequests bounds the cost of one tool batch if neither the user
	// nor the provider does.
	defaultMaxRequests = 3
	// maxLate leaves room before the cache expires. A later request, such as
	// after the machine slept, would pay to write the cache again.
	maxLate        = 15 * time.Second
	requestTimeout = 30 * time.Second
	recordTimeout  = 5 * time.Second
)

// Settings are the user's choices. A zero field leaves it to the provider.
type Settings struct {
	Enabled     *bool
	Interval    time.Duration
	MaxRequests int // of one tool batch
}

// Host is what a Turn reports to.
type Host struct {
	Provider string
	Records  core.SessionRecordStore // nil without session storage
	Debug    any                     // optional LogDiagnostic(string, map[string]any)
	Report   func(model string, usage core.Usage)
}

// Turn warms the prompt of one provider turn. A nil Turn does nothing.
type Turn struct {
	settings         Settings
	host             Host
	sessionID, model string

	mu            sync.Mutex
	warm          *core.PromptWarm
	humanWaits    int
	cancelRequest context.CancelFunc // set during a request
}

// NewTurn returns nil if req must not be warmed.
func NewTurn(settings Settings, req *core.Request, host Host) *Turn {
	if (settings.Enabled != nil && !*settings.Enabled) || req.Ephemeral || req.Persistent != nil {
		return nil
	}
	return &Turn{settings: settings, host: host, sessionID: req.SessionID}
}

// Capture returns the context for the turn's provider request.
func (t *Turn) Capture(ctx context.Context) context.Context {
	if t == nil {
		return ctx
	}
	return core.WithPromptWarmCapture(ctx, func(warm core.PromptWarm) {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.warm = &warm
	})
}

// Start warms the prompt until stop is called or ctx ends. model is the one the
// turn ran on, for accounting. The tools must run with the returned context.
// stop cancels a request in flight and waits for it.
func (t *Turn) Start(ctx context.Context, model string, anotherTurn bool) (toolCtx context.Context, stop func()) {
	if t == nil || !anotherTurn {
		return ctx, func() {}
	}
	t.mu.Lock()
	warm := t.warm
	t.warm = nil
	t.mu.Unlock()
	if warm == nil || (t.settings.Enabled == nil && !warm.DefaultOn) {
		return ctx, func() {}
	}
	if t.settings.Interval > 0 {
		warm.Interval = t.settings.Interval
	}
	if warm.MaxInterval > 0 && warm.Interval > warm.MaxInterval {
		// The cache would be gone, and shortening the interval would cost more
		// than the user agreed to.
		runtimeoutput.Debug("prompt cache keepalive skipped: the interval is too long for this cache", "model", warm.Model, "interval", warm.Interval, "max_interval", warm.MaxInterval)
		return ctx, func() {}
	}
	// A long response can use up the interval. Warming at once would also reach
	// fast tools and questions, which aren't waits yet.
	if !time.Now().Round(0).Before(warm.Started.Round(0).Add(warm.Interval)) {
		return ctx, func() {}
	}
	if t.model = model; model == "" {
		t.model = warm.Model
	}
	warmCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t.run(warmCtx, *warm)
	}()
	return core.WithHumanWait(ctx, t.beginHumanWait), func() { cancel(); <-done }
}

func (t *Turn) beginHumanWait() (end func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.humanWaits++
	if t.cancelRequest != nil {
		t.cancelRequest()
	}
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.humanWaits--
	}
}

// send makes one request unless a person is being asked something.
func (t *Turn) send(ctx context.Context, warm core.PromptWarm) (usage core.Usage, cancelled, sent bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()
	t.mu.Lock()
	asking := t.humanWaits > 0
	t.cancelRequest = cancel
	t.mu.Unlock()
	if !asking {
		usage, err = warm.Send(ctx)
	}
	t.mu.Lock()
	t.cancelRequest = nil
	t.mu.Unlock()
	return usage, err != nil && context.Cause(ctx) == context.Canceled, !asking, err
}

func (t *Turn) run(ctx context.Context, warm core.PromptWarm) {
	started := warm.Started
	for request := 1; request <= cmp.Or(t.settings.MaxRequests, warm.DefaultMaxRequests, defaultMaxRequests); request++ {
		// Wall-clock time also counts while the machine sleeps.
		due := started.Round(0).Add(warm.Interval)
		timer := time.NewTimer(time.Until(due))
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if ctx.Err() != nil || time.Now().Round(0).Sub(due) > maxLate {
			return
		}
		started = time.Now()
		usage, cancelled, sent, err := t.send(ctx, warm)
		if !sent {
			return
		}
		t.record(ctx, warm.Model, request, usage, cancelled, err)
		if err != nil || !usage.PromptCacheHit() {
			return
		}
	}
}

// record accounts for usage even if the tools finished in the meantime. It
// logs counts only: errors can quote the provider's response.
func (t *Turn) record(ctx context.Context, wireModel string, request int, usage core.Usage, cancelled bool, err error) {
	result := "hit"
	switch {
	case cancelled:
		result = "cancelled"
	case err != nil:
		result = "failed"
	case !usage.PromptCacheHit():
		result = "miss"
	}
	runtimeoutput.Debug("prompt cache keepalive", "result", result, "session_id", t.sessionID, "model", wireModel, "request", request,
		"input_tokens", usage.InputTokens, "cached_input_tokens", usage.CachedInputTokens, "cache_write_tokens", usage.CacheWriteTokens, "output_tokens", usage.OutputTokens)
	if logger, ok := t.host.Debug.(interface{ LogDiagnostic(string, map[string]any) }); ok {
		logger.LogDiagnostic("prompt_cache_keepalive", map[string]any{
			"result": result, "session_id": t.sessionID, "model": wireModel, "request": request,
			"input_tokens": usage.InputTokens, "cached_input_tokens": usage.CachedInputTokens, "cache_write_tokens": usage.CacheWriteTokens, "output_tokens": usage.OutputTokens,
		})
	}
	if usage.BillableCountersZero() {
		return
	}
	usagelog.Record(t.host.Provider, t.model, usagelog.CacheKeepalive, usage)
	if t.host.Report != nil {
		t.host.Report(t.model, usage)
	}
	if recorder, ok := t.host.Records.(core.PromptWarmRecorder); ok && t.sessionID != "" {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
		defer cancel()
		if err := recorder.RecordPromptWarm(ctx, t.sessionID, t.model, usage); err != nil {
			runtimeoutput.Debug("record prompt cache keepalive failed", "session_id", t.sessionID, "error", err)
		}
	}
}
