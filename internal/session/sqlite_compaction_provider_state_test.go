package session

import (
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestApplyCompactionCommitsProviderCheckpointInvalidationWithTranscript(t *testing.T) {
	const checkpoint = `{"continuation":"before-compaction"}`
	const injected = "injected compaction failure"
	for _, tc := range []struct {
		name    string
		trigger string
	}{
		{name: "success"},
		{name: "checkpoint deletion fails", trigger: `CREATE TRIGGER reject_compaction BEFORE DELETE ON session_provider_state
			BEGIN SELECT RAISE(ABORT, 'injected compaction failure'); END`},
		{name: "write fails after checkpoint deletion", trigger: `CREATE TRIGGER reject_compaction BEFORE UPDATE OF transcript_rev ON sessions
			WHEN NOT EXISTS (SELECT 1 FROM session_provider_state WHERE session_id = OLD.id)
			BEGIN SELECT RAISE(ABORT, 'injected compaction failure'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			store, sess := newBranchTestStore(t)
			original := addBranchTestMessage(t, store, sess.ID, core.UserText("old transcript"))
			other := seedContextStateSession(t, ctx, store)
			before, err := store.Get(ctx, sess.ID)
			must.NoErr(t, err)
			beforeRev, err := store.TranscriptRev(ctx, sess.ID)
			must.NoErr(t, err)
			providers := []string{"provider-a", "provider-b"}
			for _, id := range []string{sess.ID, other.ID} {
				for _, key := range providers {
					must.NoErr(t, store.SaveProviderState(ctx, id, key, []byte(checkpoint)))
				}
			}
			wantState := ""
			wantRows := 2
			if tc.trigger != "" {
				must.NoErr(t, must.ErrOf(store.db.ExecContext(ctx, tc.trigger)))
				wantState, wantRows = checkpoint, 1
			}

			// The automatic compaction callback uses ApplyCompaction and may
			// not reach run finalization to save a new provider checkpoint.
			result := &engine.CompactionResult{CacheRoutingID: "compacted-route", NewMessages: []core.Message{core.UserText("summary")}}
			_, _, _, err = ApplyCompaction(ctx, NewLoggingStore(store, nil), before, nil, result)
			if tc.trigger == "" {
				must.NoErr(t, err)
			} else if err == nil || !strings.Contains(err.Error(), injected) {
				t.Fatalf("ApplyCompaction error = %v, want injected failure", err)
			}

			after, err := store.Get(ctx, sess.ID)
			must.NoErr(t, err)
			wantRoute, wantSeq := before.CacheRoutingID, before.CompactionSeq
			wantCount, wantRev := before.CompactionCount, beforeRev
			if tc.trigger == "" {
				wantRoute, wantSeq = result.CacheRoutingID, original.Sequence+1
				wantCount, wantRev = before.CompactionCount+1, beforeRev+1
			}
			if after.CacheRoutingID != wantRoute || after.CompactionSeq != wantSeq || after.CompactionCount != wantCount {
				t.Fatalf("compaction metadata = %q/%d/%d, want %q/%d/%d", after.CacheRoutingID, after.CompactionSeq, after.CompactionCount, wantRoute, wantSeq, wantCount)
			}
			if rev, err := store.TranscriptRev(ctx, sess.ID); err != nil || rev != wantRev {
				t.Fatalf("transcript revision = %d, error=%v; want %d", rev, err, wantRev)
			}
			rows, err := store.GetMessages(ctx, sess.ID, 0, 0)
			if err != nil || len(rows) != wantRows || rows[0].ID != original.ID || (wantRows == 2 && rows[1].TextContent != "summary") {
				t.Fatalf("transcript rows = %+v, want %d rows including original, error=%v", rows, wantRows, err)
			}
			for _, key := range providers {
				if state, err := store.LoadProviderState(ctx, sess.ID, key); err != nil || string(state) != wantState {
					t.Fatalf("checkpoint for %s = %q, error=%v; want %q", key, state, err, wantState)
				}
				if state, err := store.LoadProviderState(ctx, other.ID, key); err != nil || string(state) != checkpoint {
					t.Fatalf("other session's checkpoint for %s = %q, error=%v", key, state, err)
				}
			}
		})
	}
}
