package serve

import (
	"context"
	"errors"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestServeForkUsesParentCacheRoutingIDOnEveryTurn(t *testing.T) {
	ctx := t.Context()
	store := sessiontest.New(t)
	const parentID = "parent-session"
	must.NoErr(t, store.Create(ctx, &session.Session{ID: parentID, Provider: "mock", Model: "mock-model"}))
	branch, err := store.CreateBranch(ctx, parentID, session.CreateBranchOptions{})
	must.NoErr(t, err)
	childID := branch.Session.ID
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("first answer").AddTextResponse("second answer")
	rt := &serveRuntime{provider: provider, engine: engine.NewEngine(provider, nil), store: store, defaultModel: "mock-model"}
	for _, text := range []string{"first fork turn", "second fork turn"} {
		if _, err := rt.Run(ctx, true, false, []core.Message{core.UserText(text)}, core.Request{SessionID: childID}); err != nil {
			t.Fatalf("Run(%q): %v", text, err)
		}
	}
	requests := provider.RecordedRequests()
	if len(requests) != 2 {
		t.Fatalf("provider saw %d requests, want 2", len(requests))
	}
	for i, request := range requests {
		if request.SessionID != childID || request.CacheRoutingID != parentID {
			t.Errorf("turn %d session/cache routing ID = %q/%q, want %q/%q", i+1, request.SessionID, request.CacheRoutingID, childID, parentID)
		}
	}
}

// Give the mocked provider a known window without setting global model limits.
type promptCacheCompactionProvider struct{ *mockprovider.MockProvider }

func (*promptCacheCompactionProvider) EffectiveInputLimit(context.Context, string) (int, error) {
	return 1000, nil
}

func TestServeRunUsesRotatedCacheRoutingIDAfterCompaction(t *testing.T) {
	ctx := t.Context()
	provider := &promptCacheCompactionProvider{mockprovider.NewMockProvider("mock").
		AddError(errors.New("Responses API error (context_length_exceeded): input exceeds the context window")).
		AddTextResponse("continuation summary").
		AddTextResponse("first answer after compaction").
		AddTextResponse("next run answer")}
	rt, _ := newServeCompactionTestRuntime(t, provider)
	rt.autoCompact = true
	sessionID := rt.sessionMeta.ID
	req := core.Request{SessionID: sessionID, Tools: []core.ToolSpec{(&serveCompactionContextTool{}).Spec()}}
	must.NoErr(t, must.ErrOf(rt.Run(ctx, true, false, []core.Message{core.UserText("continue task")}, req)), "compacting run")
	routingID := rt.sessionMeta.CacheRoutingID
	if routingID == "" || routingID == sessionID || rt.sessionMeta.CompactionCount != 1 {
		t.Fatalf("compacted runtime routing ID = %q, compaction count = %d", routingID, rt.sessionMeta.CompactionCount)
	}
	stored, err := rt.store.Get(ctx, sessionID)
	if err != nil || stored == nil || stored.CacheRoutingID != routingID {
		t.Fatalf("Get: session = %+v, error = %v, want routing ID %q", stored, err, routingID)
	}
	must.NoErr(t, must.ErrOf(rt.Run(ctx, true, false, []core.Message{core.UserText("follow up")}, req)), "next run")
	requests := provider.RecordedRequests()
	if len(requests) != 4 || requests[0].CacheRoutingID != "" || !requests[1].Ephemeral || requests[1].CacheRoutingID != "" {
		t.Fatalf("expected original turn, isolated summary, retry, and next run; got %d requests", len(requests))
	}
	for _, request := range requests[2:] {
		if request.SessionID != sessionID || request.CacheRoutingID != routingID {
			t.Errorf("session/cache routing ID = %q/%q, want %q/%q", request.SessionID, request.CacheRoutingID, sessionID, routingID)
		}
	}
}
