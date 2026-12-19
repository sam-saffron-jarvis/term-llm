package tools

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
)

// flakyLabelStore fails label writes while failures remain (negative: always).
type flakyLabelStore struct {
	*session.SQLiteStore
	failures atomic.Int32
}

func (s *flakyLabelStore) SetAgentRunLabel(ctx context.Context, id string, generation int64, label string) error {
	if n := s.failures.Load(); n != 0 {
		if n > 0 {
			s.failures.Add(-1)
		}
		return errors.New("database is locked")
	}
	return s.SQLiteStore.SetAgentRunLabel(ctx, id, generation, label)
}

type flakyHandleRunner struct {
	*handleRunner
	store *flakyLabelStore
}

func (r *flakyHandleRunner) AgentRunStore() session.AgentRunStore { return r.store }

func newFlakyLabelFixture(t *testing.T) (*handleFixture, *flakyLabelStore) {
	f := newHandleFixture(t, 2)
	flaky := &flakyLabelStore{SQLiteStore: f.store}
	f.spawn.SetRunner(&flakyHandleRunner{handleRunner: f.runner, store: flaky})
	return f, flaky
}

func (f *handleFixture) entry(t *testing.T, id string) *agentEntry {
	t.Helper()
	value, ok := processAgentEntries.Load(id)
	if !ok {
		t.Fatalf("entry %s was evicted", id)
	}
	return value.(*agentEntry)
}

func TestLabelWriteFailureIsFlushedAtFinishBeforeEviction(t *testing.T) {
	f, flaky := newFlakyLabelFixture(t)
	child := f.spawnChild(t, "Old")
	<-f.runner.entered
	f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.Handle+`","instructions":"focus","label":"New"}`)
	commit := f.runner.lastAck()
	flaky.failures.Store(1)
	commit()
	if run := f.stored(t, child.AgentID); run.Label != "Old" {
		t.Fatalf("failed write persisted: %+v", run)
	}
	close(f.runner.release)
	if out := f.call(t, WaitAgentToolName, `{"agent_ids":["`+child.Handle+`"],"max_wait":5}`); out.IsError {
		t.Fatal(out.Content)
	}
	if run := f.stored(t, child.AgentID); run.Label != "New" || run.Status != "completed" {
		t.Fatalf("finish did not flush the label: %+v", run)
	}
	commit() // a delayed duplicate acknowledgement is a no-op
	reopened, err := session.NewSQLiteStore(session.Config{Enabled: true, Path: f.dbPath})
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if run, err := reopened.GetAgentRun(context.Background(), child.AgentID); err != nil || run.Label != "New" {
		t.Fatalf("reloaded run = %+v, %v", run, err)
	}
}

func TestPersistentLabelFailureRetainsEntryUntilDeliveryFlush(t *testing.T) {
	f, flaky := newFlakyLabelFixture(t)
	child := f.spawnChild(t, "Old")
	<-f.runner.entered
	f.call(t, ContinueAgentToolName, `{"agent_id":"`+child.Handle+`","instructions":"focus","label":"New"}`)
	flaky.failures.Store(-1)
	f.runner.lastAck()()
	close(f.runner.release)
	f.call(t, WaitAgentToolName, `{"agent_ids":["`+child.Handle+`"],"max_wait":5}`)
	e := f.entry(t, child.AgentID) // retained: its label is still unsaved
	if run := f.stored(t, child.AgentID); run.Label != "Old" {
		t.Fatalf("label = %+v", run)
	}
	var local []func()
	for _, entry := range deliveryHooks().LocalEntries() {
		if entry.Record.ID == child.AgentID {
			if !entry.Dirty || entry.Record.Label != "New" {
				t.Fatalf("local entry = %+v", entry)
			}
			local = append(local, entry.ClearDirty)
		}
	}
	local[0]() // still failing: stays dirty
	if f.manager().mu.Lock(); !e.terminalUnsaved {
		f.manager().mu.Unlock()
		t.Fatal("dirty label was cleared while the write failed")
	}
	f.manager().mu.Unlock()
	flaky.failures.Store(0)
	local[0]()
	if run := f.stored(t, child.AgentID); run.Label != "New" {
		t.Fatalf("delivery flush label = %+v", run)
	}
}

func (f *handleFixture) manager() *agentManager { return f.spawn.manager }
