package serve

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	appruntime "github.com/term-llm/term-llm/internal/app/runtime"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/filetrack"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func installShutdownFileTrackStore(t *testing.T) (*filetrack.Store, string) {
	t.Helper()

	appruntime.CloseFileTrackingStore()
	path := filepath.Join(t.TempDir(), "file_history.db")
	cfg := &config.Config{FileTracking: config.FileTrackingConfig{Enabled: true, Path: path}}
	store := appruntime.FileTrackingStore(cfg)
	if store == nil {
		t.Fatal("file tracking store unavailable")
	}
	t.Cleanup(appruntime.CloseFileTrackingStore)
	return store, path
}

// shutdownTestListener observes listener shutdown without opening probe
// connections, which would themselves extend http.Server.Shutdown's drain.
type shutdownTestListener struct {
	net.Listener
	closed chan struct{}
	once   sync.Once
}

func (l *shutdownTestListener) Close() error {
	err := l.Listener.Close()
	l.once.Do(func() { close(l.closed) })
	return err
}

func startBlockingFileRecordServer(t *testing.T, store *filetrack.Store) (*serveServer, chan struct{}, <-chan error, <-chan error) {
	t.Helper()

	started := make(chan struct{})
	release := make(chan struct{})
	recordErr := make(chan error, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		_, err := store.RecordAttributedChange(context.WithoutCancel(r.Context()), filetrack.ChangeRecord{
			SessionID: "shutdown-session", RunID: "run", ToolName: "write_file", Path: "/work/changed.go",
			BeforeMissing: true, After: []byte("changed\n"), Provenance: filetrack.ProvenanceDirect,
			ClaimCoverage: filetrack.CoverageComplete, BaselineState: filetrack.BaselineNormal,
		})
		recordErr <- err
		w.WriteHeader(http.StatusNoContent)
	})

	ts := httptest.NewUnstartedServer(handler)
	ts.Listener = &shutdownTestListener{Listener: ts.Listener, closed: make(chan struct{})}
	ts.Start()
	t.Cleanup(ts.Close)

	requestErr := make(chan error, 1)
	go func() {
		resp, err := ts.Client().Get(ts.URL)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			err = resp.Body.Close()
		}
		requestErr <- err
	}()

	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("timed out waiting for file-recording handler")
	}

	return &serveServer{server: ts.Config, listener: ts.Listener, shutdownCh: make(chan struct{})}, release, recordErr, requestErr
}

func TestServeServerStopKeepsFileTrackingOpenForActiveHandler(t *testing.T) {
	store, path := installShutdownFileTrackStore(t)
	srv, release, recordErr, requestErr := startBlockingFileRecordServer(t, store)

	stopErr := make(chan error, 1)
	go func() { stopErr <- srv.Stop(context.Background()) }()

	select {
	case <-srv.shutdownCh:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("Stop did not begin shutdown")
	}

	// Wait until http.Server.Shutdown has closed the listener and is waiting
	// for the active handler; the file history store must remain usable.
	select {
	case <-srv.listener.(*shutdownTestListener).closed:
	case <-time.After(time.Second):
		close(release)
		t.Fatal("Stop did not close listener and enter handler drain")
	}
	_, usableErr := store.ListRecentRunChanges(context.Background(), "shutdown-session", -1)
	close(release)

	must.NoErr(t, <-recordErr, "active handler failed to record during shutdown")
	must.NoErr(t, <-requestErr, "request failed")
	must.NoErr(t, <-stopErr, "Stop")
	must.NoErr(t, usableErr, "file tracking closed while handler was active")

	reopened, err := filetrack.Open(path, filetrack.Options{})
	must.NoErr(t, err, "reopen file history")
	defer reopened.Close()
	changes, err := reopened.ListRecentRunChanges(context.Background(), "shutdown-session", -1)
	must.NoErr(t, err, "list persisted changes")
	if len(changes) != 1 {
		t.Fatalf("persisted changes = %d, want 1", len(changes))
	}
}

func TestServeServerStopTimeoutLeavesFileTrackingOpen(t *testing.T) {
	store, _ := installShutdownFileTrackStore(t)
	srv, release, recordErr, requestErr := startBlockingFileRecordServer(t, store)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := srv.Stop(ctx); !errors.Is(err, context.Canceled) {
		close(release)
		t.Fatalf("Stop error = %v, want context.Canceled", err)
	}

	// Shutdown returned before the active handler exited, so its retained
	// recorder must still be able to persist the already-applied mutation.
	close(release)
	must.NoErr(t, <-recordErr, "handler failed to record after timed-out Stop")
	must.NoErr(t, <-requestErr, "request failed")
}
