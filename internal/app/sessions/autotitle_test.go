package sessions

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

type trackingAutotitleStore struct {
	*session.SQLiteStore
	updateCalls         int
	generatedTitleCalls int
}

func (s *trackingAutotitleStore) Update(ctx context.Context, sess *session.Session) error {
	s.updateCalls++
	return s.SQLiteStore.Update(ctx, sess)
}

func (s *trackingAutotitleStore) UpdateGeneratedTitle(ctx context.Context, id, shortTitle, longTitle string, generatedAt time.Time, basisMsgSeq int) error {
	s.generatedTitleCalls++
	return s.SQLiteStore.UpdateGeneratedTitle(ctx, id, shortTitle, longTitle, generatedAt, basisMsgSeq)
}

func TestUpdateAutotitleDoesNotClobberConcurrentSessionMetadata(t *testing.T) {
	ctx := context.Background()
	sqlStore := sessiontest.New(t)

	original := &session.Session{
		ID:        session.NewID(),
		Provider:  "test",
		Model:     "original-model",
		Mode:      session.ModeChat,
		Status:    session.StatusActive,
		CreatedAt: time.Now().Add(-time.Hour),
		UpdatedAt: time.Now().Add(-time.Hour),
	}
	must.NoErr(t, sqlStore.Create(ctx, original), "Create")

	stale, err := sqlStore.Get(ctx, original.ID)
	must.NoErr(t, err, "Get stale candidate")
	concurrent, err := sqlStore.Get(ctx, original.ID)
	must.NoErr(t, err, "Get concurrent session")
	concurrent.Name = "Manual title"
	concurrent.TitleSource = session.TitleSourceUser
	concurrent.Pinned = true
	concurrent.Model = "new-model"
	concurrent.Status = session.StatusInterrupted
	concurrent.Goal = session.NewGoal("Preserve this goal", 1200, time.Now())
	concurrent.UpdatedAt = time.Now()
	must.NoErr(t, sqlStore.Update(ctx, concurrent), "concurrent Update")
	// Pin state is owned by the narrow pin path; Update never writes it.
	must.NoErr(t, must.ErrOf(sqlStore.SetSessionPinned(ctx, original.ID, true)), "concurrent SetSessionPinned")

	store := &trackingAutotitleStore{SQLiteStore: sqlStore}
	generatedAt := time.Now().UTC().Truncate(time.Second)
	must.NoErr(t, UpdateAutotitle(ctx, store, stale, "Generated short", "Generated long", generatedAt, 7), "UpdateAutotitle")

	if store.generatedTitleCalls != 1 {
		t.Fatalf("UpdateGeneratedTitle calls = %d, want 1", store.generatedTitleCalls)
	}
	if store.updateCalls != 0 {
		t.Fatalf("Update calls = %d, want 0", store.updateCalls)
	}

	loaded, err := sqlStore.Get(ctx, original.ID)
	must.NoErr(t, err, "Get updated session")
	if loaded.GeneratedShortTitle != "Generated short" || loaded.GeneratedLongTitle != "Generated long" || loaded.TitleBasisMsgSeq != 7 {
		t.Fatalf("generated title fields not persisted: %#v", loaded)
	}
	if loaded.TitleSource != session.TitleSourceUser {
		t.Fatalf("concurrent manual title source overwritten: got %q", loaded.TitleSource)
	}
	if loaded.Name != concurrent.Name || loaded.Pinned != concurrent.Pinned || loaded.Model != concurrent.Model || loaded.Status != concurrent.Status {
		t.Fatalf("concurrent metadata clobbered: %#v", loaded)
	}
	if loaded.Goal == nil || loaded.Goal.Objective != concurrent.Goal.Objective || loaded.Goal.TokenBudget != concurrent.Goal.TokenBudget {
		t.Fatalf("concurrent goal clobbered: %#v", loaded.Goal)
	}
	if stale.GeneratedShortTitle != "Generated short" || stale.GeneratedLongTitle != "Generated long" || stale.TitleSource != session.TitleSourceGenerated || stale.TitleBasisMsgSeq != 7 || !stale.TitleGeneratedAt.Equal(generatedAt) {
		t.Fatalf("local title fields not updated after save: %#v", stale)
	}
}

type recordingAutotitleStore struct {
	*session.NoopStore
	updated *session.Session
}

func (s *recordingAutotitleStore) Update(_ context.Context, sess *session.Session) error {
	copy := *sess
	s.updated = &copy
	return nil
}

func TestUpdateAutotitlePreservesManualTitleSourceInFallbackStore(t *testing.T) {
	sess := &session.Session{ID: session.NewID(), Name: "Manual title", TitleSource: session.TitleSourceUser}
	store := &recordingAutotitleStore{NoopStore: &session.NoopStore{}}
	generatedAt := time.Now().UTC()

	must.NoErr(t, UpdateAutotitle(context.Background(), store, sess, "generated short", "generated long", generatedAt, 3), "UpdateAutotitle")
	if store.updated == nil {
		t.Fatal("fallback store was not updated")
	}
	if store.updated.TitleSource != session.TitleSourceUser || sess.TitleSource != session.TitleSourceUser {
		t.Fatalf("manual title source changed: stored=%q in-memory=%q", store.updated.TitleSource, sess.TitleSource)
	}
	if store.updated.GeneratedShortTitle != "generated short" || sess.GeneratedShortTitle != "generated short" {
		t.Fatalf("generated title not updated: stored=%q in-memory=%q", store.updated.GeneratedShortTitle, sess.GeneratedShortTitle)
	}
}

type failingAutotitleStore struct {
	*session.NoopStore
}

func (s *failingAutotitleStore) Update(context.Context, *session.Session) error {
	return errors.New("save failed")
}

func TestUpdateAutotitleDoesNotMutateSessionOnSaveFailure(t *testing.T) {
	sess := &session.Session{ID: session.NewID(), GeneratedShortTitle: "old", TitleSource: session.TitleSourceUser}
	generatedAt := time.Now().UTC()

	err := UpdateAutotitle(context.Background(), &failingAutotitleStore{NoopStore: &session.NoopStore{}}, sess, "new short", "new long", generatedAt, 3)
	if err == nil {
		t.Fatal("UpdateAutotitle returned nil for failed save")
	}
	if sess.GeneratedShortTitle != "old" || sess.GeneratedLongTitle != "" || sess.TitleSource != session.TitleSourceUser || !sess.TitleGeneratedAt.IsZero() || sess.TitleBasisMsgSeq != 0 {
		t.Fatalf("session mutated after failed save: %#v", sess)
	}
}
