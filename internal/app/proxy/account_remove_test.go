package proxy

import (
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

// Deleting a ChatGPT route leaves its account behind. Removing that account
// must free the name so the route (with its companions) can be recreated.
func TestRemoveUnusedAccountAllowsRecreatingChatGPTRoute(t *testing.T) {
	s := testService(t)
	result := fakeChatGPTSetup(s)
	admin, csrf := loginAdmin(t, s)
	path := startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "connected", Route: "chatgpt"})

	remove := accountInput{Name: "chatgpt", Remove: true}
	webtest.Status(t, adminRequest(s, "DELETE", "accounts", remove, admin, csrf), 409, "removed an account routes still use")
	if w := adminRequest(s, "PUT", "config", map[string]any{"revision": s.snap.revision, "routes": []Route{}}, admin, csrf); w.Code != 200 {
		t.Fatalf("delete routes: %d %s", w.Code, w.Body)
	}
	if w := adminRequest(s, "POST", chatGPTSetupPath, deviceSetupInput{}, admin, csrf); w.Code != 409 || !strings.Contains(w.Body.String(), "Unused accounts") {
		t.Fatalf("leftover account should block reuse of its name: %d %s", w.Code, w.Body)
	}
	webtest.Status(t, adminRequest(s, "DELETE", "accounts", remove, admin, csrf), 200, "remove unused account")
	if _, err := s.store.account("chatgpt"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("account still stored: %v", err)
	}
	webtest.Status(t, adminRequest(s, "DELETE", "accounts", remove, admin, csrf), 404, "second removal")

	path = startChatGPTSetupTest(t, s, admin, csrf, deviceSetupInput{})
	result <- chatGPTSetupTestCredentials()
	s.deviceSetup.workers.Wait()
	deviceSetupStatusTest(t, s, admin, path, deviceSetupStatus{Status: "connected", Route: "chatgpt"})
	var names []string
	for _, route := range s.snap.config.Routes {
		names = append(names, route.Name)
	}
	if len(names) != 3 || names[0] != "chatgpt" || names[1] != "chatgpt-backend" || names[2] != "chatgpt-openai" {
		t.Fatalf("recreated routes = %v", names)
	}
}
