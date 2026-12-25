package serve

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

// cacheLifetimeProvider records the lifetime each request would be sent with.
type cacheLifetimeProvider struct {
	*mockprovider.MockProvider
	extended []bool
}

func (p *cacheLifetimeProvider) Stream(ctx context.Context, req core.Request) (core.Stream, error) {
	p.extended = append(p.extended, core.UseExtendedPromptCache(ctx, req))
	return p.MockProvider.Stream(ctx, req)
}

func newPromptCacheFixture(t *testing.T, supported bool, platform string) (*serveServer, *session.SQLiteStore, *cacheLifetimeProvider) {
	t.Helper()
	mock := mockprovider.NewMockProvider("debug").WithCapabilities(core.Capabilities{ToolCalls: true, ExtendedPromptCache: supported})
	for range 3 {
		mock.AddTextResponse("answer")
	}
	provider := &cacheLifetimeProvider{MockProvider: mock}
	s, store, rt := newAgentWakeFixtureWithProvider(t, provider)
	configureAuthorHTTPFixture(s, store, mock, nil)
	rt.platform = platform
	return s, store, provider
}

const cachePath = "/v1/sessions/" + authorHTTPSession + "/runtime/cache"

func sendCacheTurn(t *testing.T, s *serveServer) {
	t.Helper()
	if w, _ := authorHTTPJSON(t, s, http.MethodPost, "/v1/responses", `{"input":"hello","stream":false}`, "", false); w.Code != http.StatusOK {
		t.Fatalf("send = %d %s", w.Code, w.Body.String())
	}
}

func TestSessionPromptCacheAppliesToWebTurns(t *testing.T) {
	s, _, provider := newPromptCacheFixture(t, true, "web")
	sendCacheTurn(t, s)
	w, status := authorHTTPJSON(t, s, http.MethodGet, cachePath, "", "", false)
	if w.Code != http.StatusOK || status["mode"] != "auto" || status["active"] != "5m" {
		t.Fatalf("GET = %d %v", w.Code, status)
	}
	w, status = authorHTTPJSON(t, s, http.MethodPost, cachePath, `{"mode":"1h"}`, "", false)
	if w.Code != http.StatusOK || status["mode"] != "1h" || !strings.Contains(status["message"].(string), "1 hour") {
		t.Fatalf("POST = %d %v", w.Code, status)
	}
	sendCacheTurn(t, s)
	if len(provider.extended) != 2 || provider.extended[0] || !provider.extended[1] {
		t.Fatalf("1h requests = %v, want [false true]", provider.extended)
	}
}

func TestSessionPromptCacheLeavesOtherPlatformsAlone(t *testing.T) {
	s, _, provider := newPromptCacheFixture(t, true, "jobs")
	sendCacheTurn(t, s)
	if w, body := authorHTTPJSON(t, s, http.MethodPost, cachePath, `{"mode":"1h"}`, "", false); w.Code != http.StatusOK {
		t.Fatalf("POST = %d %v", w.Code, body)
	}
	sendCacheTurn(t, s)
	if len(provider.extended) != 2 || provider.extended[1] {
		t.Fatalf("1h requests = %v, want none", provider.extended)
	}
}

func TestSessionPromptCacheRejections(t *testing.T) {
	s, store, _ := newPromptCacheFixture(t, false, "web")
	must.NoErr(t, store.Create(t.Context(), &session.Session{ID: "cache-child", ParentID: authorHTTPSession, IsSubagent: true}))
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		message                  string
	}{
		{"unsupported model", http.MethodPost, cachePath, `{"mode":"1h"}`, http.StatusConflict, "only applies to Claude"},
		{"bad value", http.MethodPost, cachePath, `{"mode":"2h"}`, http.StatusBadRequest, "expected auto, 5m, or 1h"},
		{"missing value", http.MethodPost, cachePath, `{}`, http.StatusBadRequest, "expected auto, 5m, or 1h"},
		{"sub-agent", http.MethodPost, "/v1/sessions/cache-child/runtime/cache", `{"mode":"1h"}`, http.StatusConflict, "subagent"},
		{"missing session", http.MethodGet, "/v1/sessions/nope/runtime/cache", "", http.StatusNotFound, "not found"},
		{"method", http.MethodDelete, cachePath, "", http.StatusMethodNotAllowed, "not allowed"},
	} {
		w, _ := authorHTTPJSON(t, s, tc.method, tc.path, tc.body, "", false)
		if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.message) {
			t.Errorf("%s = %d %s, want %d %q", tc.name, w.Code, w.Body.String(), tc.status, tc.message)
		}
	}
}
