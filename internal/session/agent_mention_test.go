package session

import (
	"context"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestAgentMentionPartRoundTripKeepsProviderContextOffVisibleSurfaces(t *testing.T) {
	const visible = "ask @agent:codebase to inspect this"
	const hidden = "<term_llm_agent_mentions>hidden-delegation-sentinel</term_llm_agent_mentions>"
	input := core.Message{Role: core.RoleUser, Parts: []core.Part{
		{Type: core.PartText, Text: visible},
		{Type: core.PartAgentMention, Text: hidden},
	}}
	stored := NewMessage("session", input, 0)
	if stored.TextContent != visible || strings.Contains(stored.ExtractTextContent(), "hidden-delegation-sentinel") {
		t.Fatalf("visible text leaked provider context: text=%q extracted=%q", stored.TextContent, stored.ExtractTextContent())
	}

	partsJSON, err := stored.PartsJSONForStorage(false)
	must.NoErr(t, err)
	var roundTrip Message
	must.NoErr(t, roundTrip.SetPartsFromJSON(partsJSON))
	roundTrip.TextContent = roundTrip.ExtractTextContent()
	if roundTrip.TextContent != visible || len(roundTrip.Parts) != 2 || roundTrip.Parts[1].Type != core.PartAgentMention {
		t.Fatalf("session round trip = %#v", roundTrip)
	}
	providerMessage := roundTrip.ToLLMMessage()
	if got := core.MessageText(providerMessage); !strings.Contains(got, visible) || !strings.Contains(got, hidden) {
		t.Fatalf("provider conversion lost delegation context: %q", got)
	}
	if providerMessage.Parts[1].Type != core.PartText || roundTrip.Parts[1].Type != core.PartAgentMention {
		t.Fatalf("provider conversion mutated structural storage: provider=%#v stored=%#v", providerMessage.Parts, roundTrip.Parts)
	}

	sess := &Session{ID: NewID(), Name: "agent mentions", Provider: "mock", Model: "mock", Mode: ModeChat}
	store := openTestStore(t, ":memory:")
	ctx := context.Background()
	must.NoErr(t, store.Create(ctx, sess))
	stored.SessionID = sess.ID
	must.NoErr(t, store.AddMessage(ctx, sess.ID, stored))
	loaded, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil || len(loaded) != 1 || loaded[0].TextContent != visible || loaded[0].Parts[1].Type != core.PartAgentMention {
		t.Fatalf("SQLite round trip = %#v, err=%v", loaded, err)
	}
	if results, err := store.Search(ctx, SearchOptions{Query: "hidden-delegation-sentinel", Limit: 10}); err != nil || len(results) != 0 {
		t.Fatalf("hidden provider context entered history search: %#v, err=%v", results, err)
	}
	if results, err := store.Search(ctx, SearchOptions{Query: "codebase", Limit: 10}); err != nil || len(results) != 1 {
		t.Fatalf("visible text missing from history search: %#v, err=%v", results, err)
	}
}
