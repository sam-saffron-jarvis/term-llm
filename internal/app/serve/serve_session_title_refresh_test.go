package serve

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
)

const refreshID = "web-ongoing"
const refreshResult = `{"short_title":"Coastal train times","long_title":"Finding an evening coastal train home","confidence":0.9}`

func titleRefreshFixture(t *testing.T, outcome session.ResponseRunState, turns int) (*serveServer, *session.SQLiteStore) {
	t.Helper()
	ctx := context.Background()
	store := newServeAutoTitleTestStore(t, refreshID)
	msgs, err := store.GetMessages(ctx, refreshID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateGeneratedTitle(ctx, refreshID, "Old cache", "Original question about a stale cache", time.Now(), msgs[len(msgs)-1].Sequence); err != nil {
		t.Fatal(err)
	}
	lease, err := store.AdmitResponseRun(ctx, session.ResponseRunAdmission{ResponseID: "resp_title", SessionID: refreshID, RunEpoch: 1, OwnerInstanceID: "web", StartedAt: time.Now(), LeaseDuration: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	add := func(m core.Message) { addTitleRefineMessage(t, store, refreshID, m) }
	if turns > 1 {
		add(core.UserText("Find a coastal train"))
		add(core.AssistantText("Where to?"))
	}
	add(core.UserText("[Context Compaction]\nEarlier request"))
	add(core.StallGuardNudgeText("internal nudge"))
	add(core.UserText("Back home this evening"))
	for i := 0; i < 85; i++ {
		add(core.ToolResultMessage(fmt.Sprint(i), "lookup", "private tool payload", nil))
	}
	add(core.AssistantText("The last train leaves at 21:00."))
	rev, err := store.TranscriptRev(ctx, refreshID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.FinalizeResponseRun(ctx, session.ResponseRunTerminal{ResponseID: "resp_title", OwnerInstanceID: "web", FencingToken: lease.FencingToken, Outcome: outcome, FinalRev: rev, DurableOutputCount: 1}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Serve: config.ServeConfig{AutoTitle: true}, Providers: map[string]config.ProviderConfig{"mock": {}}}
	return &serveServer{store: session.NewLoggingStore(store, nil), cfgRef: cfg, autoTitleProviderFactory: func(key string) (core.Provider, error) { t.Fatal("unexpected provider call"); return nil, nil }}, store
}

func postRefresh(s *serveServer, body string, linked bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/"+refreshID+"/title/refresh", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if linked {
		req = linkeddevices.WithDevicePrincipal(req, linkeddevices.DevicePrincipal{DeviceID: "peer", Scope: linkeddevices.ScopeWebV1})
	}
	w := httptest.NewRecorder()
	s.handleSessionByID(w, req)
	return w
}

const completedTitle = `{"response_id":"resp_title"}`

func TestSessionTitleRefresh(t *testing.T) {
	s, store := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	ctx := context.Background()
	before, _ := store.Get(ctx, refreshID)
	provider := mockprovider.NewMockProvider("title").AddTextResponse(refreshResult)
	s.autoTitleProviderFactory = func(key string) (core.Provider, error) {
		if key != "mock" {
			t.Fatalf("provider %q", key)
		}
		return provider, nil
	}
	if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":true`) {
		t.Fatalf("refresh: %d %s", w.Code, w.Body.String())
	}
	// A different Web process has no memory of the previous request.
	s = &serveServer{store: store, cfgRef: s.cfgRef, autoTitleProviderFactory: s.autoTitleProviderFactory}
	if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
		t.Fatalf("duplicate: %d %s", w.Code, w.Body.String())
	}
	if provider.CurrentTurn() != 1 {
		t.Fatalf("provider turns: %d", provider.CurrentTurn())
	}
	prompt := core.MessageText(provider.RecordedRequests()[0].Messages[1])
	for _, text := range []string{"coastal train", "Back home", "21:00"} {
		if !strings.Contains(prompt, text) {
			t.Errorf("missing %q from %s", text, prompt)
		}
	}
	for _, text := range []string{"GitHub", "private tool", "Earlier request", "internal nudge"} {
		if strings.Contains(prompt, text) {
			t.Errorf("unexpected %q in %s", text, prompt)
		}
	}
	after, err := store.Get(ctx, refreshID)
	if err != nil || after.GeneratedShortTitle != "Coastal train times" || after.TitleBasisMsgSeq <= before.TitleBasisMsgSeq || !before.UpdatedAt.Equal(after.UpdatedAt) || !s.webSessionEntryFromSession(after).TitleGenerated {
		t.Fatalf("title metadata: %+v %v", after, err)
	}
}

func TestSessionTitleRefreshConditions(t *testing.T) {
	s, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	if w := postRefresh(s, completedTitle, true); w.Code != 403 {
		t.Fatal(w.Code)
	}
	if w := postRefresh(s, `{}`, false); w.Code != 400 {
		t.Fatal(w.Code)
	}
	for _, body := range []string{`{"response_id":"old"}`, `{"response_id":"resp_title","agent":"other"}`, `{"response_id":"resp_title","project_id":"other"}`} {
		if w := postRefresh(s, body, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	s.cfgRef.Serve.AutoTitle = false
	postRefresh(s, completedTitle, false)
	one, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 1)
	postRefresh(one, completedTitle, false)
	failed, _ := titleRefreshFixture(t, session.ResponseRunFailed, 2)
	postRefresh(failed, completedTitle, false)
}

func TestSessionTitleRefreshStaleResults(t *testing.T) {
	for _, change := range []string{"manual", "archived", "new message", "another title", "busy", "abstain"} {
		t.Run(change, func(t *testing.T) {
			s, store := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
			ctx := context.Background()
			provider := mockprovider.NewMockProvider("title")
			s.autoTitleProviderFactory = func(string) (core.Provider, error) {
				current, err := store.Get(ctx, refreshID)
				if err != nil {
					t.Fatal(err)
				}
				switch change {
				case "manual":
					current.Name = "My name"
				case "archived":
					current.Archived = true
				case "new message":
					addTitleRefineMessage(t, store, refreshID, core.UserText("new work"))
				case "another title":
					current.GeneratedShortTitle = "Concurrent refinement"
				case "busy":
					_, err = store.AdmitResponseRun(ctx, session.ResponseRunAdmission{SessionID: refreshID, ResponseID: "next", OwnerInstanceID: "web", RunEpoch: 2, StartedAt: time.Now(), LeaseDuration: time.Minute})
				case "abstain":
					return provider.AddTextResponse(`{"confidence":0}`), nil
				}
				if err != nil {
					t.Fatal(err)
				}
				if err := store.Update(ctx, current); err != nil {
					t.Fatal(err)
				}
				return provider.AddTextResponse(refreshResult), nil
			}
			for range 2 {
				if w := postRefresh(s, completedTitle, false); w.Code != 200 || !strings.Contains(w.Body.String(), `"updated":false`) {
					t.Fatal(w.Code, w.Body.String())
				}
			}
			got, _ := store.Get(ctx, refreshID)
			if provider.CurrentTurn() != 1 || got.GeneratedShortTitle == "Coastal train times" || (change == "manual" && got.Name != "My name") {
				t.Fatalf("turns %d name %q title %q", provider.CurrentTurn(), got.Name, got.GeneratedShortTitle)
			}
		})
	}
}

func TestSessionTitleRefreshConcurrentClients(t *testing.T) {
	s, _ := titleRefreshFixture(t, session.ResponseRunCompleted, 2)
	provider := newGatedFirstTurnProvider(mockprovider.NewMockProvider("title").AddTextResponse(refreshResult))
	s.autoTitleProviderFactory = func(string) (core.Provider, error) { return provider, nil }
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postRefresh(s, completedTitle, false) }()
	select {
	case <-provider.entered:
	case <-time.After(3 * time.Second):
		close(provider.release)
		t.Fatal("refresh did not reach the model")
	}
	second := postRefresh(s, completedTitle, false)
	close(provider.release)
	winner := <-first
	if provider.CurrentTurn() != 1 || !strings.Contains(winner.Body.String(), `"updated":true`) || !strings.Contains(second.Body.String(), `"updated":false`) {
		t.Fatalf("turns %d: %s / %s", provider.CurrentTurn(), winner.Body.String(), second.Body.String())
	}
}
