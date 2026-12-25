package session

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func newAttentionTestStore(t *testing.T) (*SQLiteStore, context.Context, string) {
	t.Helper()
	return newAttentionTestStoreAt(t, ":memory:")
}

func newFileAttentionTestStore(t *testing.T) (*SQLiteStore, context.Context, string) {
	t.Helper()
	return newAttentionTestStoreAt(t, filepath.Join(t.TempDir(), "sessions.db"))
}

func newAttentionTestStoreAt(t *testing.T, path string) (*SQLiteStore, context.Context, string) {
	t.Helper()
	store := openTestStore(t, path)
	ctx := context.Background()
	id := NewID()
	must.NoErr(t, store.Create(ctx, &Session{ID: id, Provider: "test", Model: "test", Origin: OriginWeb, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	return store, ctx, id
}

func admitAttentionRun(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID, responseID, owner string, startedRev int64) ResponseRunLease {
	t.Helper()
	lease, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: responseID, SessionID: sessionID,
		RunEpoch: time.Now().UnixNano(), OwnerInstanceID: owner, StartedRev: startedRev, StartedAt: time.Now(), LeaseDuration: time.Minute})
	must.NoErr(t, err)
	return lease
}

func TestAttentionSequencePreventsLateAcknowledgementFromClearingNewRun(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	storeID, err := store.StoreInstanceID(ctx)
	must.NoErr(t, err)
	firstLease := admitAttentionRun(t, store, ctx, sessionID, "resp_first", "owner", 1)
	first, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_first", OwnerInstanceID: "owner",
		FencingToken: firstLease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: 2, DurableOutputCount: 1})
	must.NoErr(t, err)
	secondLease := admitAttentionRun(t, store, ctx, sessionID, "resp_second", "owner", 2)
	second, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_second", OwnerInstanceID: "owner",
		FencingToken: secondLease.FencingToken, Outcome: ResponseRunFailed, FinalRev: 3})
	must.NoErr(t, err)
	if second.LatestAttentionSeq <= first.LatestAttentionSeq {
		t.Fatalf("markers did not advance: first=%d second=%d", first.LatestAttentionSeq, second.LatestAttentionSeq)
	}
	state, err := store.MarkAttentionSeen(ctx, sessionID, storeID, first.LatestAttentionSeq)
	must.NoErr(t, err)
	if !state.Unseen || state.SeenThroughSeq != first.LatestAttentionSeq || state.LatestAttentionSeq != second.LatestAttentionSeq {
		t.Fatalf("late acknowledgement cleared newer marker: %+v", state)
	}
	if _, err := store.MarkAttentionSeen(ctx, sessionID, storeID, second.LatestAttentionSeq+1); !errors.Is(err, ErrAttentionConflict) {
		t.Fatalf("over-latest acknowledgement error = %v", err)
	}
	state, err = store.MarkAttentionSeen(ctx, sessionID, storeID, second.LatestAttentionSeq)
	if err != nil || state.Unseen {
		t.Fatalf("latest acknowledgement = %+v, %v", state, err)
	}
}

func TestResponseRunFenceIsAtomicWithTranscriptWriteAndCheckpoint(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_fenced", "owner", 0)
	fencedCtx := WithResponseRunFence(ctx, ResponseRunFence{ResponseID: "resp_fenced", OwnerInstanceID: "owner",
		FencingToken: lease.FencingToken, DurableOutputCount: 1})
	first := &Message{Role: core.RoleAssistant, TextContent: "durable", Sequence: -1, ResponseID: "resp_fenced"}
	rev, err := store.AddMessageWithTranscriptRev(fencedCtx, sessionID, first)
	must.NoErr(t, err)
	state, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_fenced", OwnerInstanceID: "owner",
		FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted})
	must.NoErr(t, err)
	if state.FinalRev != rev {
		t.Fatalf("atomic checkpoint final_rev=%d, want %d", state.FinalRev, rev)
	}
	stale := &Message{Role: core.RoleAssistant, TextContent: "late", Sequence: -1, ResponseID: "resp_fenced"}
	if _, err := store.AddMessageWithTranscriptRev(fencedCtx, sessionID, stale); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("stale fenced write error = %v", err)
	}
	batch := []*Message{
		{Role: core.RoleDeveloper, TextContent: "activity", Sequence: -1, ResponseID: "resp_fenced"},
		{Role: core.RoleUser, TextContent: "retry", Sequence: -1, ResponseID: "resp_fenced"},
	}
	if _, err := store.AppendMessagesWithTranscriptRev(fencedCtx, sessionID, batch); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("stale fenced batch error = %v", err)
	}
	if batch[0].ID != 0 || batch[1].ID != 0 {
		t.Fatalf("rolled-back batch mutated IDs: %#v", batch)
	}
	messages, err := store.GetMessages(ctx, sessionID, 0, 0)
	must.NoErr(t, err)
	if len(messages) != 1 || messages[0].TextContent != "durable" {
		t.Fatalf("stale transcript write committed: %+v", messages)
	}
}

func TestSharedStoreRecoveryFencesOtherProcessTranscriptWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	ownerStore := openTestStore(t, path)
	recoveryStore := openTestStore(t, path)
	ctx := context.Background()
	sessionID := NewID()
	must.NoErr(t, ownerStore.Create(ctx, &Session{ID: sessionID, Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	lease := admitAttentionRun(t, ownerStore, ctx, sessionID, "resp_shared", "process-one", 0)
	must.NoErr(t, must.ErrOf(ownerStore.db.ExecContext(ctx, `UPDATE serve_response_lifecycle SET lease_expires_at=? WHERE response_id=?`, time.Now().Add(-time.Minute).UnixMilli(), "resp_shared")))
	if recovered, err := recoveryStore.RecoverExpiredResponseRuns(ctx, 10); err != nil || len(recovered) != 1 {
		t.Fatalf("shared-store recovery = %+v, %v", recovered, err)
	}
	fencedCtx := WithResponseRunFence(ctx, ResponseRunFence{ResponseID: "resp_shared", OwnerInstanceID: "process-one",
		FencingToken: lease.FencingToken, DurableOutputCount: 1})
	late := &Message{Role: core.RoleAssistant, TextContent: "late output", Sequence: -1, ResponseID: "resp_shared"}
	if _, err := ownerStore.AddMessageWithTranscriptRev(fencedCtx, sessionID, late); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("other-process stale write error = %v", err)
	}
	messages, err := recoveryStore.GetMessages(ctx, sessionID, 0, 0)
	if err != nil || len(messages) != 0 {
		t.Fatalf("other-process stale output committed: %+v, %v", messages, err)
	}
}

func TestAdmitResponseRunRejectsForeignTurnOwner(t *testing.T) {
	cases := []struct {
		name    string
		prepare func(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID string)
		owner   string
		wantErr error
	}{
		{
			name: "foreign running lease blocks admission",
			prepare: func(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID string) {
				admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
			},
			owner:   "owner-b",
			wantErr: ErrSessionTurnOwned,
		},
		{
			name: "same owner may admit again",
			prepare: func(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID string) {
				admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
			},
			owner: "owner-a",
		},
		{
			name: "finalized lease releases the session",
			prepare: func(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID string) {
				lease := admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
				must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_a",
					OwnerInstanceID: "owner-a", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted})))
			},
			owner: "owner-b",
		},
		{
			name: "expired foreign lease stops blocking",
			prepare: func(t *testing.T, store *SQLiteStore, ctx context.Context, sessionID string) {
				admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
				must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `UPDATE serve_response_lifecycle SET lease_expires_at = ?
					WHERE response_id = ?`, time.Now().Add(-time.Minute).UnixMilli(), "resp_a")))
			},
			owner: "owner-b",
		},
		{
			name:  "free session admits",
			owner: "owner-b",
		},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			store, ctx, sessionID := newAttentionTestStore(t)
			if testCase.prepare != nil {
				testCase.prepare(t, store, ctx, sessionID)
			}
			_, err := store.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp_b", SessionID: sessionID,
				RunEpoch: 2, OwnerInstanceID: testCase.owner, StartedAt: time.Now(), LeaseDuration: time.Minute})
			if testCase.wantErr != nil {
				if !errors.Is(err, testCase.wantErr) {
					t.Fatalf("admission error = %v, want %v", err, testCase.wantErr)
				}
				var count int
				must.NoErr(t, store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM serve_response_lifecycle
					WHERE response_id = ?`, "resp_b").Scan(&count))
				if count != 0 {
					t.Fatalf("rejected admission left %d lifecycle rows", count)
				}
				return
			}
			must.NoErr(t, err, "admission error")
		})
	}
}

func TestForeignTurnOwnerReportsOtherProcessOnly(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	if owner, err := store.ForeignTurnOwner(ctx, sessionID, "owner-b"); err != nil || owner != "" {
		t.Fatalf("idle session owner = %q, %v", owner, err)
	}
	admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
	if owner, err := store.ForeignTurnOwner(ctx, sessionID, "owner-b"); err != nil || owner != "owner-a" {
		t.Fatalf("foreign owner = %q, %v", owner, err)
	}
	if owner, err := store.ForeignTurnOwner(ctx, sessionID, "owner-a"); err != nil || owner != "" {
		t.Fatalf("own lease reported as foreign: %q, %v", owner, err)
	}
}

func TestLoggingStorePreservesTurnOwnedSentinel(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	admitAttentionRun(t, store, ctx, sessionID, "resp_a", "owner-a", 0)
	warnings := 0
	logging := NewLoggingStore(store, func(string, ...any) { warnings++ })
	lifecycle, ok := AsServeResponseLifecycleStore(logging)
	if !ok {
		t.Fatal("logging store does not expose the lifecycle capability")
	}
	_, err := lifecycle.AdmitResponseRun(ctx, ResponseRunAdmission{ResponseID: "resp_b", SessionID: sessionID,
		RunEpoch: 2, OwnerInstanceID: "owner-b", StartedAt: time.Now(), LeaseDuration: time.Minute})
	if !errors.Is(err, ErrSessionTurnOwned) {
		t.Fatalf("wrapped admission error = %v, want %v", err, ErrSessionTurnOwned)
	}
	if warnings != 0 {
		t.Fatalf("expected conflict logged %d warnings", warnings)
	}
	if owner, err := lifecycle.ForeignTurnOwner(ctx, sessionID, "owner-b"); err != nil || owner != "owner-a" {
		t.Fatalf("wrapped foreign owner = %q, %v", owner, err)
	}
}

func TestGetAttentionBatchChunksBeyondSQLiteVariableLimit(t *testing.T) {
	store, ctx, firstID := newAttentionTestStore(t)
	lastID := NewID()
	must.NoErr(t, store.Create(ctx, &Session{ID: lastID, Provider: "test", Model: "test", CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	for index, id := range []string{firstID, lastID} {
		must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `INSERT INTO session_attention(session_id,latest_attention_seq,response_id,outcome,updated_at)
			VALUES(?,?,?,?,?)`, id, index+1, fmt.Sprintf("resp-%d", index), ResponseRunCompleted, time.Now().UnixMilli())))
	}
	ids := make([]string, 0, 501)
	ids = append(ids, firstID)
	for index := 1; index < 500; index++ {
		ids = append(ids, fmt.Sprintf("missing-%03d", index))
	}
	ids = append(ids, lastID)
	states, err := store.GetAttentionBatch(ctx, ids)
	must.NoErr(t, err)
	if len(states) != 2 || states[lastID].LatestAttentionSeq != 2 {
		t.Fatalf("chunked attention states = %+v", states)
	}
}

func TestCancelledAttentionRequiresDurableOutput(t *testing.T) {
	for _, test := range []struct {
		name     string
		finalRev int64
		outputs  int
		want     bool
	}{
		{name: "empty", finalRev: 7, want: false},
		{name: "revision advanced", finalRev: 8, want: true},
		{name: "durable output", finalRev: 7, outputs: 1, want: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			store, ctx, sessionID := newAttentionTestStore(t)
			lease := admitAttentionRun(t, store, ctx, sessionID, "resp_cancel", "owner", 7)
			state, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_cancel", OwnerInstanceID: "owner",
				FencingToken: lease.FencingToken, Outcome: ResponseRunCancelled, FinalRev: test.finalRev, DurableOutputCount: test.outputs})
			must.NoErr(t, err)
			if state.Unseen != test.want {
				t.Fatalf("unseen=%v, want %v: %+v", state.Unseen, test.want, state)
			}
		})
	}
}

func TestOwnerCanFinalizeAfterLeaseExpiryBeforeOrphanCAS(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_grace", "owner", 1)
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `UPDATE serve_response_lifecycle SET lease_expires_at=? WHERE response_id=?`, time.Now().Add(-time.Second).UnixMilli(), "resp_grace")))
	state, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_grace", OwnerInstanceID: "owner",
		FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: 2})
	if err != nil || !state.Unseen || state.Outcome != ResponseRunCompleted {
		t.Fatalf("owned finalization inside recovery grace = %+v, %v", state, err)
	}
}

func TestOwnTranscriptRevIsRecordedOnlyForCommittedWrites(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	if _, ok := store.OwnTranscriptRev(sessionID); ok {
		t.Fatal("own revision reported before any write")
	}
	rev, err := store.AddMessageWithTranscriptRev(ctx, sessionID, &Message{Role: core.RoleUser, TextContent: "mine", Sequence: -1})
	must.NoErr(t, err)
	if own, ok := store.OwnTranscriptRev(sessionID); !ok || own != rev {
		t.Fatalf("own revision after commit = %d,%v want %d", own, ok, rev)
	}
	// A write rejected by the fence rolls back its revision bump; it must not
	// leave an own-revision that a later foreign write could coincide with.
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_lost", "owner", 0)
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_lost", OwnerInstanceID: "owner",
		FencingToken: lease.FencingToken, Outcome: ResponseRunCancelled})))
	fencedCtx := WithResponseRunFence(ctx, ResponseRunFence{ResponseID: "resp_lost", OwnerInstanceID: "owner", FencingToken: lease.FencingToken})
	if _, err := store.AddMessageWithTranscriptRev(fencedCtx, sessionID, &Message{Role: core.RoleAssistant, TextContent: "late", Sequence: -1}); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("fenced write after loss = %v", err)
	}
	if own, ok := store.OwnTranscriptRev(sessionID); !ok || own != rev {
		t.Fatalf("own revision after rolled-back write = %d,%v want %d", own, ok, rev)
	}
}

func TestExpiredRunRecoveryFencesLateOwner(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_orphan", "dead-owner", 4)
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `UPDATE serve_response_lifecycle SET lease_expires_at=? WHERE response_id=?`, time.Now().Add(-time.Minute).UnixMilli(), "resp_orphan")))
	recovered, err := store.RecoverExpiredResponseRuns(ctx, 10)
	must.NoErr(t, err)
	if len(recovered) != 1 || recovered[0].Outcome != ResponseRunOrphaned || !recovered[0].Unseen {
		t.Fatalf("recovered = %+v", recovered)
	}
	if err := store.CheckpointResponseRun(ctx, ResponseRunCheckpoint{ResponseID: "resp_orphan", OwnerInstanceID: "dead-owner", FencingToken: lease.FencingToken, FinalRev: 99}); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("late checkpoint error = %v", err)
	}
	if _, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_orphan", OwnerInstanceID: "dead-owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: 9}); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("late terminal error = %v", err)
	}
	state, err := store.GetAttention(ctx, sessionID)
	if err != nil || state.Outcome != ResponseRunOrphaned {
		t.Fatalf("orphan marker overwritten: %+v, %v", state, err)
	}
}

func TestAttentionSnapshotIncludesCompleteSetsAndStablePagination(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_done", "owner", 0)
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_done", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: 1})))
	other := NewID()
	must.NoErr(t, store.Create(ctx, &Session{ID: other, Provider: "test", Model: "test", Origin: OriginWeb, CreatedAt: time.Now(), UpdatedAt: time.Now()}))
	_ = admitAttentionRun(t, store, ctx, other, "resp_running", "owner", 0)
	unseen, err := store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindUnseen, Limit: 1})
	must.NoErr(t, err)
	if unseen.ProtocolVersion != 1 || len(unseen.Items) != 1 || unseen.Items[0].SessionID != sessionID || unseen.Items[0].SessionNumber <= 0 {
		t.Fatalf("unseen page = %+v", unseen)
	}
	running, err := store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindRunning, Limit: 1, SnapshotVersion: unseen.SnapshotVersion})
	must.NoErr(t, err)
	if len(running.Items) != 1 || running.Items[0].SessionID != other || running.Items[0].SessionNumber <= 0 || running.StoreInstanceID != unseen.StoreInstanceID {
		t.Fatalf("running page = %+v", running)
	}
}

func TestResponseInteractionRequiredIsLevelTriggeredAndFenced(t *testing.T) {
	store, ctx, sessionID := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, sessionID, "resp_input", "owner", 0)
	since := time.Now().UTC().Add(-time.Minute)
	must.NoErr(t, store.SetResponseRunInteractionState(ctx, ResponseRunInteractionState{
		ResponseID: "resp_input", OwnerInstanceID: "owner", FencingToken: lease.FencingToken,
		Revision: 4, Count: 2, Kinds: []string{"approval.shell", "ask_user"}, RequiredSince: since,
	}))
	page, err := store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindInputRequired, Limit: 10})
	must.NoErr(t, err)
	if page.ProtocolVersion != 2 || len(page.Items) != 1 {
		t.Fatalf("input-required page = %+v", page)
	}
	item := page.Items[0]
	if item.SessionID != sessionID || !item.InteractionRequired || item.PendingInteractionCount != 2 ||
		len(item.PendingInteractionKinds) != 2 || item.InteractionStateRev != 4 {
		t.Fatalf("input-required item = %+v", item)
	}
	// An older asynchronous projection cannot clear a newer prompt set.
	must.NoErr(t, store.SetResponseRunInteractionState(ctx, ResponseRunInteractionState{
		ResponseID: "resp_input", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Revision: 3,
	}))
	page, err = store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindInputRequired, Limit: 10})
	if err != nil || len(page.Items) != 1 || page.Items[0].PendingInteractionCount != 2 {
		t.Fatalf("stale projection changed level: %+v, %v", page, err)
	}
	if err := store.SetResponseRunInteractionState(ctx, ResponseRunInteractionState{
		ResponseID: "resp_input", OwnerInstanceID: "other", FencingToken: lease.FencingToken, Revision: 5,
	}); !errors.Is(err, ErrResponseRunLeaseLost) {
		t.Fatalf("stale owner error = %v", err)
	}
	must.NoErr(t, must.ErrOf(store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "resp_input", OwnerInstanceID: "owner",
		FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted})))
	page, err = store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindInputRequired, Limit: 10})
	if err != nil || len(page.Items) != 0 {
		t.Fatalf("terminal run remained input-required: %+v, %v", page, err)
	}
}

func TestReadOnlyStoreDoesNotAdvertiseDurableAttention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.db")
	writable, err := NewSQLiteStore(Config{Enabled: true, Path: path})
	must.NoErr(t, err)
	must.NoErr(t, writable.Close())
	readOnly, err := NewSQLiteStore(Config{Enabled: true, Path: path, ReadOnly: true})
	must.NoErr(t, err)
	defer readOnly.Close()
	if _, ok := AsAttentionStore(readOnly); ok {
		t.Fatal("read-only store advertised attention writes")
	}
	if _, ok := AsAttentionBatchStore(readOnly); ok {
		t.Fatal("read-only store advertised attention projection")
	}
	if _, ok := AsServeResponseLifecycleStore(readOnly); ok {
		t.Fatal("read-only store advertised response lifecycle writes")
	}
	if _, ok := AsResponseRunInteractionStore(readOnly); ok {
		t.Fatal("read-only store advertised response interaction writes")
	}
}

func TestAttentionReseenAfterLifecycleRetention(t *testing.T) {
	store, ctx, id := newAttentionTestStore(t)
	lease := admitAttentionRun(t, store, ctx, id, "retained", "owner", 0)
	latest, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "retained", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: 1})
	must.NoErr(t, err)
	must.NoErr(t, must.ErrOf(store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, AttentionSourceWeb)))
	// Retention prunes seen terminal lifecycle rows, including the latest.
	must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, `DELETE FROM serve_response_lifecycle WHERE session_id = ?`, id)))
	must.NoErr(t, must.ErrOf(store.MarkAttentionUnseen(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq)), "unseen after retention")
	seen, err := store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, AttentionSourceManual)
	if err != nil || seen.Unseen || seen.SeenThroughSeq != latest.LatestAttentionSeq {
		t.Fatalf("re-seen after retention = %+v, %v", seen, err)
	}
}

func TestAttentionManualUnseenRevisions(t *testing.T) {
	for _, count := range []int{1, 2} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			store, ctx, id := newAttentionTestStore(t)
			var latest AttentionState
			var previous int64
			for i := 0; i < count; i++ {
				previous = latest.LatestAttentionSeq
				response := fmt.Sprintf("manual-%d", i)
				lease := admitAttentionRun(t, store, ctx, id, response, "owner", int64(i))
				var err error
				latest, err = store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: response, OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted, FinalRev: int64(i + 1)})
				must.NoErr(t, err)
			}
			if _, err := store.MarkAttentionUnseen(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq); !errors.Is(err, ErrAttentionConflict) {
				t.Fatalf("not-yet-seen unseen: %v", err)
			}
			seen, err := store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, "web")
			if err != nil || seen.SeenRev != 1 || seen.SeenSource != "web" || seen.Unseen || !seen.Changed {
				t.Fatalf("seen=%+v err=%v", seen, err)
			}
			noop, err := store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, "hub")
			if err != nil || noop.SeenRev != 1 || noop.SeenSource != "web" || noop.Changed {
				t.Fatalf("noop=%+v err=%v", noop, err)
			}
			for _, tc := range []struct {
				store string
				seq   int64
			}{{"wrong", latest.LatestAttentionSeq}, {latest.StoreInstanceID, latest.LatestAttentionSeq + 1}, {latest.StoreInstanceID, 0}, {latest.StoreInstanceID, previous}} {
				if _, err := store.MarkAttentionUnseen(ctx, id, tc.store, tc.seq); !errors.Is(err, ErrAttentionConflict) {
					t.Fatalf("conflict %+v: %v", tc, err)
				}
			}
			unseen, err := store.MarkAttentionUnseen(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq)
			if err != nil || unseen.SeenThroughSeq != previous || unseen.SeenRev != 2 || unseen.SeenSource != "manual" || !unseen.Unseen || !unseen.Changed || !unseen.SeenAt.IsZero() {
				t.Fatalf("unseen=%+v previous=%d err=%v", unseen, previous, err)
			}
			page, err := store.ListAttention(ctx, AttentionListOptions{Kind: AttentionKindUnseen})
			if err != nil || len(page.Items) != 1 || page.Items[0].SeenRev != 2 || page.Items[0].SeenSource != "manual" || page.Items[0].SeenThroughSeq != previous {
				t.Fatalf("unseen page=%+v err=%v", page, err)
			}
			seen, err = store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, "unknown")
			if err != nil || seen.SeenRev != 3 || seen.SeenSource != "" || seen.Unseen {
				t.Fatalf("re-seen=%+v err=%v", seen, err)
			}
			batch, err := store.GetAttentionBatch(ctx, []string{id})
			if err != nil || batch[id].SeenRev != 3 {
				t.Fatalf("batch=%+v err=%v", batch, err)
			}
			if _, err := store.MarkAttentionUnseen(ctx, "missing", latest.StoreInstanceID, latest.LatestAttentionSeq); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing session: %v", err)
			}
		})
	}
}

func TestAttentionSeenSources(t *testing.T) {
	for _, source := range []string{"web", "tui", "hub", "manual", "", "invalid"} {
		t.Run(source, func(t *testing.T) {
			store, ctx, id := newAttentionTestStore(t)
			lease := admitAttentionRun(t, store, ctx, id, "source", "owner", 0)
			latest, err := store.FinalizeResponseRun(ctx, ResponseRunTerminal{ResponseID: "source", OwnerInstanceID: "owner", FencingToken: lease.FencingToken, Outcome: ResponseRunCompleted})
			must.NoErr(t, err)
			state, err := store.MarkAttentionSeenFrom(ctx, id, latest.StoreInstanceID, latest.LatestAttentionSeq, source)
			want := source
			if source == "invalid" {
				want = ""
			}
			if err != nil || state.SeenSource != want {
				t.Fatalf("source=%q state=%+v err=%v", source, state, err)
			}
		})
	}
}
