package moneytimeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/term-llm/term-llm/internal/filelock"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestTimelineWarmerHandoffAfterOwnerStops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "timeline.db")
	synctest.Test(t, func(t *testing.T) {
		db := rollupFixtureAt(t, path)
		startWorker := func() (context.CancelFunc, <-chan struct{}) {
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				Backfill(ctx, path)
			}()
			return cancel, done
		}
		stopOwner, ownerDone := startWorker()
		defer stopOwner()
		synctest.Wait()
		if unlock, err := filelock.TryLock(path + ".rollup.lock"); !errors.Is(err, filelock.ErrContended) {
			if unlock != nil {
				unlock()
			}
			t.Fatalf("owner did not lock: %v", err)
		}
		stopSurvivor, survivorDone := startWorker()
		defer stopSurvivor()
		synctest.Wait()
		select {
		case <-survivorDone:
			t.Fatal("overlapping worker exited instead of waiting for the lock")
		default:
		}
		stopOwner()
		<-ownerDone
		insertRollup(t, db, "after-owner", time.Now().Add(-time.Hour).UnixMilli(), 0)
		time.Sleep(time.Second)
		synctest.Wait()
		var dirty, rollups int
		must.NoErr(t, db.QueryRow(`SELECT (SELECT count(*) FROM money_rollup_dirty), (SELECT count(*) FROM money_rollup)`).Scan(&dirty, &rollups))
		if dirty != 0 || rollups == 0 {
			t.Fatalf("survivor did not clean newly dirty slot: %d dirty, %d rollups", dirty, rollups)
		}
		stopSurvivor()
		<-survivorDone
	})
}

func TestTimelineWarmerLockFailureAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rollup.lock")
	if _, err := warmerLock(t.Context(), filepath.Join(path, "missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unexpected real lock error: %v", err)
	}
	unlock, err := filelock.TryLock(path)
	must.NoErr(t, err)
	defer unlock()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		result := make(chan error, 1)
		go func() {
			_, err := warmerLock(ctx, path)
			result <- err
		}()
		synctest.Wait()
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) {
			t.Fatalf("lock retry did not report cancellation: %v", err)
		}
	})
}

func TestTimelineWarmerFailureBackoffAndRecovery(t *testing.T) {
	var failures warmerFailures
	var logged []string
	logf := func(format string, args ...any) { logged = append(logged, fmt.Sprintf(format, args...)) }
	now := time.Unix(0, 0)
	for i, seconds := range []time.Duration{1, 2, 4, 8, 16, 30, 30} {
		err := errors.New("database is locked")
		if i > 1 {
			err = errors.New("disk is full")
		}
		if delay := failures.record(err, now, logf); delay != seconds*time.Second {
			t.Fatalf("failure %d delay: %s, want %ds", i+1, delay, seconds)
		}
		now = now.Add(seconds * time.Second)
	}
	if got := failures.record(nil, now, logf); got != 0 {
		t.Fatalf("recovery delay: %s", got)
	}
	failures.record(nil, now, logf)
	if got := failures.record(errors.New("disk is full"), now, logf); got != time.Second {
		t.Fatalf("new failure delay: %s", got)
	}
	want := []string{
		"proxy: timeline warmer stalled: database is locked",
		"proxy: timeline warmer recovered after 7 failures over 1m31s",
		"proxy: timeline warmer stalled: disk is full",
	}
	if !reflect.DeepEqual(logged, want) {
		t.Fatalf("logged %q, want %q", logged, want)
	}
}
