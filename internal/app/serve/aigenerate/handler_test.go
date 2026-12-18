package aigenerate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/llm/providers/opencompat"
)

func postAIGenerate(ctx context.Context, body string, linked bool) *httptest.ResponseRecorder {
	r := httptest.NewRequestWithContext(ctx, http.MethodPost, "/admin/ai/generate", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if linked {
		r = linkeddevices.WithDevicePrincipal(r, linkeddevices.DevicePrincipal{DeviceID: "phone", Scope: linkeddevices.ScopeWebV1})
	}
	w := httptest.NewRecorder()
	Handler(&config.Config{})(w, r)
	return w
}

func useProvider(t *testing.T, factory func(*config.Config) (core.Provider, string, error)) {
	t.Helper()
	old := newProvider
	newProvider = factory
	t.Cleanup(func() { newProvider = old })
}

const aiGenerateBody = `{"model":"fast","instructions":"Draft SKILL.md","input":"lint Go"}`

func TestHandlerOwnerOnlyAndBounded(t *testing.T) {
	provider := mockprovider.NewMockProvider("fake").AddTextResponse("---\nname: lint\n---\n")
	calls := 0
	useProvider(t, func(*config.Config) (core.Provider, string, error) {
		calls++
		return provider, "fake:cheap", nil
	})
	if w := postAIGenerate(context.Background(), aiGenerateBody, true); w.Code != http.StatusForbidden {
		t.Fatalf("linked device = %d", w.Code)
	}
	for _, body := range []string{
		`{"model":"openai:gpt-5","instructions":"x","input":"y"}`,
		`{"model":"fast","instructions":"x","input":"y","tools":["shell"]}`,
		`{"model":"fast","instructions":"x","input":"y","session":"abc"}`,
		`{"model":"fast","instructions":"x"}`,
	} {
		if w := postAIGenerate(context.Background(), body, false); w.Code != http.StatusBadRequest {
			t.Fatalf("%s = %d", body, w.Code)
		}
	}
	if calls != 0 {
		t.Fatal("rejected requests created a provider")
	}
	w := postAIGenerate(context.Background(), aiGenerateBody, false)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"model":"fake:cheap"`) || !strings.Contains(w.Body.String(), `name: lint`) {
		t.Fatalf("generate = %d %s", w.Code, w.Body)
	}
	if sent := provider.RecordedRequests(); len(sent) != 1 || len(sent[0].Tools) != 0 || !sent[0].Ephemeral {
		t.Fatalf("provider requests = %+v", sent)
	}
}

func TestHandlerHidesProviderErrors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		factory func(*config.Config) (core.Provider, string, error)
		status  int
	}{
		{"unavailable", func(*config.Config) (core.Provider, string, error) {
			return nil, "", errors.New("missing key sk-unavailable-secret")
		}, http.StatusServiceUnavailable},
		{"failed", func(*config.Config) (core.Provider, string, error) {
			return mockprovider.NewMockProvider("fake").AddError(errors.New("401 sk-failed-secret")), "fake:cheap", nil
		}, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useProvider(t, tc.factory)
			w := postAIGenerate(context.Background(), aiGenerateBody, false)
			if w.Code != tc.status || strings.Contains(w.Body.String(), "secret") {
				t.Fatalf("response = %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestHandlerCancellationAndConcurrency(t *testing.T) {
	started := make(chan struct{}, 3)
	useProvider(t, func(*config.Config) (core.Provider, string, error) {
		started <- struct{}{}
		return mockprovider.NewMockProvider("fake").AddTurn(mockprovider.MockTurn{Text: "late", Delay: time.Minute}), "fake:cheap", nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 2)
	for range 2 {
		go func() { done <- postAIGenerate(ctx, aiGenerateBody, false).Code }()
	}
	<-started
	<-started
	if w := postAIGenerate(context.Background(), aiGenerateBody, false); w.Code != http.StatusTooManyRequests {
		t.Fatalf("third concurrent generation = %d", w.Code)
	}
	cancel()
	<-done
	<-done
	if running.Load() != 0 {
		t.Fatalf("slots leaked: %d", running.Load())
	}
}

func TestHandlerLifecycle(t *testing.T) {
	truncated := &scripted{events: []core.Event{{Type: core.EventTextDelta, Text: "half"}, {Type: core.EventDone, TerminationReason: "max_tokens"}}}
	useProvider(t, func(*config.Config) (core.Provider, string, error) { return truncated, "fake:cheap", nil })
	if w := postAIGenerate(context.Background(), aiGenerateBody, false); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "maxOutputTokens") || !truncated.closed {
		t.Fatalf("truncated = %d %s, closed %v", w.Code, w.Body, truncated.closed)
	}

	// A provider-side cancellation on a live request is a failure, not silence.
	cancelled := &scripted{err: context.Canceled}
	useProvider(t, func(*config.Config) (core.Provider, string, error) { return cancelled, "fake:cheap", nil })
	if w := postAIGenerate(context.Background(), aiGenerateBody, false); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), ErrFailed.Error()) || !cancelled.closed {
		t.Fatalf("provider cancellation = %d %s", w.Code, w.Body)
	}

	// A request aborted before it starts never creates (or bills) a provider.
	useProvider(t, func(*config.Config) (core.Provider, string, error) {
		t.Fatal("provider created for an aborted request")
		return nil, "", nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	postAIGenerate(ctx, aiGenerateBody, false)
}

func TestHandlerReportsTypedOutputLimitsAsTruncation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		end    error
		status int
		kind   string
	}{
		{"responses", &corestream.ResponsesIncompleteError{Reason: "max_output_tokens"}, http.StatusUnprocessableEntity, "output_truncated"},
		{"compat", fmt.Errorf("sk-secret: %w", &opencompat.OutputLimitError{Provider: "secret-provider", Limit: 2048}), http.StatusUnprocessableEntity, "output_truncated"},
		{"other incomplete", &corestream.ResponsesIncompleteError{Reason: "secret_filter"}, http.StatusBadGateway, "generation_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &scripted{events: []core.Event{{Type: core.EventTextDelta, Text: "half-draft"}}, end: tc.end}
			useProvider(t, func(*config.Config) (core.Provider, string, error) { return provider, "fake:cheap", nil })
			w := postAIGenerate(context.Background(), aiGenerateBody, false)
			var body struct {
				Error struct{ Type, Message string }
			}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != tc.status || body.Error.Type != tc.kind || !provider.closed {
				t.Fatalf("response = %d %s, closed %v", w.Code, w.Body, provider.closed)
			}
			for _, leak := range []string{"secret", "Responses API", "half-draft"} {
				if strings.Contains(w.Body.String(), leak) {
					t.Fatalf("response reveals %q: %s", leak, w.Body)
				}
			}
		})
	}
}

func TestHandlerGeneratesWithTheDebugProvider(t *testing.T) {
	cfg := &config.Config{DefaultProvider: "debug", Providers: map[string]config.ProviderConfig{"debug": {Model: "slow", FastModel: "fast"}}}
	r := httptest.NewRequest(http.MethodPost, "/admin/ai/generate", strings.NewReader(`{"instructions":"x","input":"y"}`))
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	Handler(cfg)(w, r)
	var result Result
	if err := json.Unmarshal(w.Body.Bytes(), &result); err != nil || w.Code != http.StatusOK || result.Model != "debug:fast" || result.Text == "" {
		t.Fatalf("debug generation = %d %+v %v", w.Code, result, err)
	}
}
