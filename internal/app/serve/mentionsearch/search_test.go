package mentionsearch

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/mentions"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestMentionSnapshotCoalescesConcurrentBuilds(t *testing.T) {
	root := t.TempDir()
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	s := &Search{Build: func(_ context.Context, gotRoot string, _ mentions.BuildOptions) (*mentions.Snapshot, error) {
		if gotRoot != root {
			t.Errorf("root = %q, want %q", gotRoot, root)
		}
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return &mentions.Snapshot{Root: root, BuiltAt: time.Now()}, nil
	}}
	errCh := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() {
			_, err := s.Snapshot(context.Background(), root)
			errCh <- err
		}()
	}
	<-started
	close(release)
	for i := 0; i < 2; i++ {
		must.NoErr(t, <-errCh)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("build calls = %d, want 1", got)
	}
}

func TestMentionSnapshotBacksOffAfterFailedRefresh(t *testing.T) {
	root := t.TempDir()
	var calls atomic.Int32
	attempted := make(chan struct{})
	snapshot := &mentions.Snapshot{Root: root, BuiltAt: time.Now().Add(-time.Minute)}
	s := &Search{
		mentionsByRoot: map[string]*cacheEntry{
			root: {snapshot: snapshot, builtAt: time.Now().Add(-time.Minute)},
		},
		Build: func(context.Context, string, mentions.BuildOptions) (*mentions.Snapshot, error) {
			if calls.Add(1) == 1 {
				close(attempted)
			}
			return nil, errors.New("transient git failure")
		},
	}
	got, err := s.Snapshot(context.Background(), root)
	if err != nil || got != snapshot {
		t.Fatalf("stale snapshot = %#v, err=%v", got, err)
	}
	<-attempted
	for i := 0; i < 10_000; i++ {
		s.mentionsCacheMu.Lock()
		building := s.mentionsByRoot[root].building != nil
		s.mentionsCacheMu.Unlock()
		if !building {
			break
		}
		runtime.Gosched()
		if i == 9_999 {
			t.Fatal("failed refresh did not complete")
		}
	}
	for i := 0; i < 20; i++ {
		must.NoErr(t, must.ErrOf(s.Snapshot(context.Background(), root)))
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("failed refresh calls = %d, want one backed-off attempt", got)
	}
}

func TestMentionSnapshotRejectsNewRootWhenAllCacheEntriesBuild(t *testing.T) {
	started := make(chan struct{}, serveMentionCacheMaxEntries)
	release := make(chan struct{})
	s := &Search{Build: func(_ context.Context, root string, _ mentions.BuildOptions) (*mentions.Snapshot, error) {
		started <- struct{}{}
		<-release
		return &mentions.Snapshot{Root: root, BuiltAt: time.Now()}, nil
	}}
	errCh := make(chan error, serveMentionCacheMaxEntries)
	for i := 0; i < serveMentionCacheMaxEntries; i++ {
		root := filepath.Join(t.TempDir(), fmt.Sprintf("root-%d", i))
		go func() {
			_, err := s.Snapshot(context.Background(), root)
			errCh <- err
		}()
	}
	for i := 0; i < serveMentionCacheMaxEntries; i++ {
		<-started
	}
	if _, err := s.Snapshot(context.Background(), filepath.Join(t.TempDir(), "overflow")); err == nil {
		t.Fatal("cache accepted a fifth root while every bounded entry was building")
	}
	close(release)
	for i := 0; i < serveMentionCacheMaxEntries; i++ {
		must.NoErr(t, <-errCh)
	}
	s.mentionsCacheMu.Lock()
	defer s.mentionsCacheMu.Unlock()
	if len(s.mentionsByRoot) > serveMentionCacheMaxEntries {
		t.Fatalf("cache entries = %d, max = %d", len(s.mentionsByRoot), serveMentionCacheMaxEntries)
	}
}
