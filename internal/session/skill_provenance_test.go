package session

import (
	"context"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
)

func TestSkillActivationProvenanceRoundTripsAndStaysOutOfProviderParts(t *testing.T) {
	store, err := NewSQLiteStore(Config{Enabled: true, Path: ":memory:"})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	sess := &Session{ID: "skill-session", Provider: "mock", Model: "mock", CreatedAt: time.Now(), UpdatedAt: time.Now()}
	if err := store.Create(ctx, sess); err != nil {
		t.Fatal(err)
	}
	message := &Message{
		SessionID: sess.ID,
		Role:      core.RoleDeveloper,
		Parts: []core.Part{
			{Type: core.PartSkillActivation, SkillActivation: &core.SkillActivationProvenance{
				Name:           "review",
				SourcePath:     "/repo/.skills/review",
				Origin:         "user",
				Execution:      "isolated",
				RawArguments:   "internal/config",
				RunID:          "skill-1",
				ChildSessionID: "child-1",
			}},
			{Type: core.PartText, Text: "historical expanded instructions"},
		},
		TextContent: "historical expanded instructions",
		CreatedAt:   time.Now(),
		Sequence:    -1,
	}
	if err := store.AddMessage(ctx, sess.ID, message); err != nil {
		t.Fatal(err)
	}

	messages, err := store.GetMessages(ctx, sess.ID, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(messages) != 1 || len(messages[0].Parts) != 2 {
		t.Fatalf("stored messages = %#v", messages)
	}
	provenance := messages[0].Parts[0].SkillActivation
	if provenance == nil || provenance.Name != "review" || provenance.SourcePath != "/repo/.skills/review" || provenance.ChildSessionID != "child-1" {
		t.Fatalf("round-tripped provenance = %#v", provenance)
	}
	providerMessage := messages[0].ToLLMMessage()
	if len(providerMessage.Parts) != 1 || providerMessage.Parts[0].Type != core.PartText || providerMessage.Parts[0].Text != "historical expanded instructions" {
		t.Fatalf("provider message parts = %#v, want only instruction text", providerMessage.Parts)
	}
}
