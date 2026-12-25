package memory

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/llm/core"
	memorydb "github.com/term-llm/term-llm/internal/memory"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/sessiontest"
)

func TestMemoryMinePersistedSubagentFiltering(t *testing.T) {
	ctx := context.Background()
	sessionPath := filepath.Join(t.TempDir(), "sessions.db")
	writer := sessiontest.Open(t, sessionPath)

	quietAt := time.Now().Add(-time.Hour)
	sessions := []session.Session{
		{ID: "root", Status: session.StatusComplete},
		{ID: "web", Status: session.StatusActive, Origin: session.OriginWeb},
		{ID: "child", ParentID: "root", IsSubagent: true, Status: session.StatusComplete},
		{ID: "active-child", ParentID: "root", IsSubagent: true, Status: session.StatusActive},
		{ID: "grandchild", ParentID: "child", IsSubagent: true, Status: session.StatusComplete},
		{ID: "skill-child", Name: "/skill @developer: task", ParentID: "root", IsSubagent: true, Status: session.StatusComplete},
	}
	for i := range sessions {
		sess := &sessions[i]
		sess.Provider = "test"
		sess.Model = "test-model"
		sess.Agent = "developer"
		sess.CreatedAt = quietAt
		sess.UpdatedAt = quietAt
		if err := writer.Create(ctx, sess); err != nil {
			t.Fatalf("Create(%s): %v", sess.ID, err)
		}
		for range 4 {
			must.NoErr(t, writer.AddMessage(ctx, sess.ID, session.NewMessage(sess.ID, core.UserText("synthetic activity"), -1)))
		}
	}
	// Backdate synthetic activity without sleeping through the quiet period.
	db, err := sql.Open("sqlite", sessionPath)
	must.NoErr(t, err)
	defer db.Close()
	must.NoErr(t, must.ErrOf(db.ExecContext(ctx, "UPDATE sessions SET updated_at = ?", quietAt)))

	// Mine reads sessions back from SQLite, where IsSubagent is not persisted.
	reader, err := session.NewStore(session.Config{Enabled: true, Path: sessionPath, ReadOnly: true})
	must.NoErr(t, err)
	defer reader.Close()
	memStore, err := memorydb.NewStore(memorydb.Config{Path: filepath.Join(t.TempDir(), "memory.db")})
	must.NoErr(t, err)
	defer memStore.Close()
	summaries, err := listMemorySourceSessions(ctx, reader, "developer")
	must.NoErr(t, err)

	for _, include := range []bool{false, true} {
		name := "exclude"
		want := []string{"root", "web"}
		if include {
			name = "include"
			want = []string{"active-child", "child", "grandchild", "root", "skill-child", "web"}
		}
		t.Run(name, func(t *testing.T) {
			opts := MineOptions{Env: testEnv("", "developer"), IncludeSubagents: include}
			var mined []string
			_, err := opts.walkMineCandidates(ctx, reader, memStore, summaries, "", func(_, _ int, candidate memoryMineCandidate) (memoryMineCandidateVisitResult, error) {
				mined = append(mined, candidate.Session.ID)
				return memoryMineCandidateVisitResult{Attempted: true, Successful: true}, nil
			})
			must.NoErr(t, err)
			slices.Sort(mined)
			if !slices.Equal(mined, want) {
				t.Errorf("mining candidates = %v, want %v", mined, want)
			}

			candidates, err := opts.collectInsightCandidates(ctx, reader, memStore, summaries, "")
			must.NoErr(t, err)
			var insights []string
			for _, candidate := range candidates {
				insights = append(insights, candidate.Session.ID)
			}
			slices.Sort(insights)
			if !slices.Equal(insights, want) {
				t.Errorf("insight candidates = %v, want %v", insights, want)
			}
		})
	}
}

func TestMemoryMineSubagentFlagWithoutParent(t *testing.T) {
	store := &candidateDiscoveryStore{sessions: map[string]*session.Session{
		"child": {ID: "child", IsSubagent: true},
	}}
	for _, include := range []bool{false, true} {
		opts := MineOptions{Env: testEnv("", ""), IncludeSubagents: include}
		_, eligible, err := opts.buildMemoryMineCandidate(context.Background(), store, session.SessionSummary{ID: "child"}, "", time.Time{})
		must.NoErr(t, err)
		if eligible != include {
			t.Errorf("IncludeSubagents=%v: eligible=%v", include, eligible)
		}
	}
}
