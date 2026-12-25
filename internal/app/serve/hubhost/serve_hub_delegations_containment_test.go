package hubhost

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func seedDelegationsFile(t *testing.T, path string, records []hub.Delegation) {
	t.Helper()
	data, err := json.Marshal(struct {
		Delegations []hub.Delegation `json:"delegations"`
	}{Delegations: records})
	must.NoErr(t, err)
	must.NoErr(t, os.WriteFile(path, append(data, '\n'), 0o600))
}

func TestHubDelegationListContainsSilentReverseNode(t *testing.T) {
	prevBudget := hubDelegationCapRefreshBudget
	prevTimeout := hubDelegationCapRefreshTimeout
	hubDelegationCapRefreshBudget = 120 * time.Millisecond
	hubDelegationCapRefreshTimeout = 80 * time.Millisecond
	t.Cleanup(func() {
		hubDelegationCapRefreshBudget = prevBudget
		hubDelegationCapRefreshTimeout = prevTimeout
	})

	s, ts, bad, peer, connection := containmentHub(t)
	delegationsPath := filepath.Join(t.TempDir(), "delegations.json")
	s.delegations = hub.NewDelegationStore(delegationsPath)
	// This peer continues reading (and thus answers WebSocket pings), but never
	// answers a jobs API request. It is live, not disconnected or write-blocked.
	requests := make(chan struct{}, 32)
	go func() {
		for {
			var frame hubReverseRequest
			if peer.ReadJSON(&frame) != nil {
				return
			}
			if frame.Type == hubReverseFrameRequest {
				requests <- struct{}{}
			}
		}
	}()
	backend := newFakeTargetJobs(t)
	backend.setRun("succeeded", "finished", "")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go RunReverseConnector(ctx, ts.URL, "healthy", "good", backend.server.URL, "/chat", backend.server.Client())
	waitForReverseNode(t, s, "healthy")
	// More silent records than workers prove healthy refresh is not stuck behind
	// a FIFO backlog of many requests to the same unresponsive target.
	records := make([]hub.Delegation, 0, 25)
	for i := 0; i < 24; i++ {
		records = append(records, hub.Delegation{ID: fmt.Sprintf("bad-%02d", i), OriginNode: "origin", TargetNode: bad.ID, JobID: "job", RunID: "run", Status: "running", CreatedAt: time.Now().Add(-time.Hour + time.Duration(i)*time.Second)})
	}
	records = append(records, hub.Delegation{ID: "healthy-record", OriginNode: "origin", TargetNode: "healthy", JobID: "job", RunID: "run", Status: "running", CreatedAt: time.Now()})
	seedDelegationsFile(t, delegationsPath, records)
	reqCtx, stop := context.WithCancel(context.Background())
	defer stop()
	req := httptest.NewRequest(http.MethodGet, "/api/delegations", nil).WithContext(reqCtx)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { s.handler().ServeHTTP(rec, req); close(done) }()
	select {
	case <-requests:
	case <-time.After(2 * time.Second):
		t.Fatal("silent reverse node did not receive jobs request")
	}
	// Prove heartbeat liveness, not just a connected registry flag: the peer
	// must answer an actual ping while it withholds the jobs response.
	beforePong := connection.lastSeenValue()
	must.NoErr(t, connection.conn.WriteControl(websocket.PingMessage, []byte("containment"), time.Now().Add(2*time.Second)))
	pongWatchdog := time.After(2 * time.Second)
	for !connection.lastSeenValue().After(beforePong) {
		select {
		case <-pongWatchdog:
			t.Fatal("silent jobs peer did not answer heartbeat ping")
		default:
			runtime.Gosched()
		}
	}
	t.Log("silent jobs peer answered heartbeat ping without answering jobs request")
	select {
	case <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("delegation dashboard read exceeded refresh budget with a heartbeat-live silent reverse node")
	}
	webtest.Status(t, rec, http.StatusOK)
	var result struct {
		Delegations []hub.Delegation `json:"delegations"`
	}
	must.NoErr(t, json.Unmarshal(rec.Body.Bytes(), &result))
	for _, d := range result.Delegations {
		if d.ID == "healthy-record" {
			if d.Status != "succeeded" {
				t.Fatalf("healthy delegation not refreshed: %+v", d)
			}
			return
		}
	}
	t.Fatal("healthy delegation omitted")
}
