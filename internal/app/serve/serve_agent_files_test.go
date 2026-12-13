package serve

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/agents"
)

func requestAgentFiles(t *testing.T, s *serveServer, method, contentType, body string, wantStatus int) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, "/admin/agents/files", strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	s.handleAgentFiles(w, r)
	if w.Code != wantStatus || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("agent files returned %d, %v, %q; want %d and no-store", w.Code, w.Header(), w.Body.String(), wantStatus)
	}
	return w
}

func TestAgentFilesAdminWire(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := &serveServer{}
	t.Cleanup(s.closeEventBroker)
	post := func(body string, status int) []byte {
		t.Helper()
		return requestAgentFiles(t, s, http.MethodPost, "application/json", body, status).Body.Bytes()
	}
	var saved agents.AgentFilesSaved
	body := post(`{"op":"create","name":"Wire Ada","files":{"agent.yaml":{"data":"e30="},"interjection_id":{"data":"AP8="},"empty":{"data":""}}}`, 200)
	if err := json.Unmarshal(body, &saved); err != nil || saved.Name != "Wire Ada" || len(saved.Revisions) != 3 || saved.Revisions["interjection_id"] == nil {
		t.Fatalf("create response = %s, %v", body, err)
	}
	for _, tc := range []struct{ path, bytes string }{{"interjection_id", "AP8="}, {"empty", ""}} {
		var read struct {
			Data     *string `json:"data"`
			Revision string  `json:"revision"`
		}
		body := post(`{"op":"read","name":"Wire Ada","path":"`+tc.path+`"}`, 200)
		if err := json.Unmarshal(body, &read); err != nil || read.Data == nil || *read.Data != tc.bytes || saved.Revisions[tc.path] == nil || read.Revision != *saved.Revisions[tc.path] {
			t.Fatalf("read response = %s, %v", body, err)
		}
	}
	post(`{"op":"list","name":"Wire Ada"}`, 200)
	post(`{"op":"update","name":"Wire Ada","files":{"interjection_id":null},"if_match":{"interjection_id":"stale"}}`, 409)
	if _, seq, _ := s.ensureEventBroker().Position(); seq != 1 {
		t.Fatalf("before update: sequence = %d, want just the successful create", seq)
	}
	var updated agents.AgentFilesSaved
	body = post(`{"op":"update","name":"Wire Ada","files":{"interjection_id":null}}`, 200)
	if err := json.Unmarshal(body, &updated); err != nil || len(updated.Revisions) != 1 {
		t.Fatalf("update response = %s, %v", body, err)
	}
	if revision, exists := updated.Revisions["interjection_id"]; !exists || revision != nil {
		t.Fatalf("deleted file revision = %+v", updated)
	}
	post(`{"op":"read","name":"Wire Ada","path":"interjection_id"}`, 404)
	if _, seq, _ := s.ensureEventBroker().Position(); seq != 2 {
		t.Fatalf("sequence = %d, want exactly two successful writes", seq)
	}
}

func TestAgentFilesAdminRejectsMalformedRequests(t *testing.T) {
	s := &serveServer{}
	requestAgentFiles(t, s, http.MethodGet, "", "", 405)
	requestAgentFiles(t, s, http.MethodPost, "text/plain", `{"op":"list","name":"Ada"}`, 415)
	for _, body := range []string{
		`null`,
		`{"op":"list","name":"Ada"} {}`,
		`{"op":"list","name":"Ada","op":"create"}`,
		`{"op":"list","name":"Ada","unexpected":true}`,
		`{"op":"list","name":"Ada","files":{}}`,
		`{"op":"read","name":"Ada"}`,
		`{"op":"create","name":"Ada","files":{"agent.yaml":{}}}`,
		`{"op":"create","name":"Ada","files":{"agent.yaml":{"data":"not base64!"}}}`,
		`{"op":"create","name":"Ada","files":{"agent.yaml":{"data":"e30=","extra":true}}}`,
		`{"op":"create","name":"Ada","files":{"agent.yaml":null}}`,
		`{"op":"unknown","name":"Ada"}`,
	} {
		requestAgentFiles(t, s, http.MethodPost, "application/json", body, 400)
	}
}
