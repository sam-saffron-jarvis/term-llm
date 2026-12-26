package ask

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm/core"
	corestream "github.com/term-llm/term-llm/internal/llm/core/stream"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAskJSONRetryDiscard(t *testing.T) {
	configHome := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", configHome)
	configDir := filepath.Join(configHome, "term-llm")
	must.NoErr(t, os.MkdirAll(configDir, 0o700))
	must.NoErr(t, os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(`
default_provider: mock
providers: {mock: {model: mock-model}}
sessions: {enabled: false}
skills: {enabled: false}
`), 0o600))

	for _, tc := range []struct {
		name, firstText string
		want            []string
	}{
		{"after text", "bad", []string{"bad", "attempt.discard", "retry", "good", "done"}},
		{"before text", "", []string{"retry", "good", "done"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &disconnectingJSONProvider{
				MockProvider: mockprovider.NewMockProvider("mock").AddTextResponse("good"),
				firstText:    tc.firstText,
			}
			var stdout, stderr bytes.Buffer
			deps := testDependencies(&stdout, &stderr)
			deps.NewProvider = func(*config.Config, bool) (core.Provider, error) { return provider, nil }
			err := Run(t.Context(), []string{"Explain git rebase"}, Options{JSON: true, Text: true, MaxTurns: 5}, deps)
			if err != nil {
				t.Fatalf("Run() error: %v\nstderr: %s", err, &stderr)
			}

			var text strings.Builder
			var timeline []string
			for _, event := range parseJSONL(t, stdout.String()) {
				switch event["type"] {
				case "text.delta":
					delta := event["text"].(string)
					text.WriteString(delta)
					timeline = append(timeline, delta)
				case "attempt.discard":
					text.Reset()
					fallthrough
				case "retry", "done":
					timeline = append(timeline, event["type"].(string))
				}
			}
			if got := text.String(); got != "good" {
				t.Errorf("reconstructed text = %q, want good", got)
			}
			if !slices.Equal(timeline, tc.want) {
				t.Errorf("stream timeline = %q, want %q", timeline, tc.want)
			}
		})
	}
}

type disconnectingJSONProvider struct {
	*mockprovider.MockProvider
	firstText string
	started   bool
}

func (p *disconnectingJSONProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	if p.started {
		return p.MockProvider.Stream(ctx, req)
	}
	p.started = true
	return corestream.New(ctx, func(_ context.Context, send corestream.Sender) error {
		if p.firstText != "" {
			if err := send.Send(core.Event{Type: core.EventTextDelta, Text: p.firstText}); err != nil {
				return err
			}
		}
		return &corestream.StreamIncompleteError{Transport: "test stream", Terminal: "done"}
	}), nil
}
