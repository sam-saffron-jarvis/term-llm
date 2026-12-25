package shell

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func TestServeShellManagerShutdownPermanentlyDisablesLazyCreation(t *testing.T) {
	srv := &Endpoints{}
	const callers = 32
	start := make(chan struct{})
	results := make(chan *Manager, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			manager, err := srv.Manager(func(string) bool { return false })
			if err == nil {
				results <- manager
				return
			}
			if !errors.Is(err, ErrClosed) {
				t.Errorf("shellManager error = %v", err)
			}
		}()
	}
	close(start)
	srv.Close()
	wg.Wait()
	close(results)

	for manager := range results {
		if !manager.closed {
			t.Fatal("manager returned during shutdown remained open")
		}
	}
	if manager, err := srv.Manager(func(string) bool { return false }); manager != nil || !errors.Is(err, ErrClosed) {
		t.Fatalf("shellManager after shutdown = (%p, %v), want nil shell manager closed", manager, err)
	}
	srv.mu.Lock()
	closed, manager := srv.closed, srv.manager
	srv.mu.Unlock()
	if !closed || manager != nil {
		t.Fatalf("shutdown state = closed %t manager %p", closed, manager)
	}
}

func TestSameOriginShellRequestAcceptsHubBackendHost(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "http://reverse.local/v1/sessions/s1/shell", nil)
	req.Header.Set("Origin", "https://hub.example")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	if !SameOriginRequest(req) {
		t.Fatal("same-origin Hub browser request was rejected because the transport replaced Host")
	}
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	if SameOriginRequest(req) {
		t.Fatal("cross-site browser request was accepted")
	}
}
