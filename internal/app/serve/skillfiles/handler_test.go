package skillfiles

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/linkeddevices"
)

func postSkillFiles(t *testing.T, cfg *config.Config, body string, linked bool, want int) map[string]any {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/admin/skills/files", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if linked {
		r = linkeddevices.WithDevicePrincipal(r, linkeddevices.DevicePrincipal{DeviceID: "phone", Scope: linkeddevices.ScopeWebV1})
	}
	w := httptest.NewRecorder()
	Handler(cfg)(w, r)
	if w.Code != want || !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("%s: status %d %q, want %d", body, w.Code, w.Body, want)
	}
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return out
}

func TestHandlerWire(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	cfg := &config.Config{Skills: config.SkillsConfig{AutoInvoke: true}}
	// ---\nname: wire\ndescription: Wire\ndisable-model-invocation: true\n---\nBody $ARGUMENTS\n
	manifest := "LS0tCm5hbWU6IHdpcmUKZGVzY3JpcHRpb246IFdpcmUKZGlzYWJsZS1tb2RlbC1pbnZvY2F0aW9uOiB0cnVlCi0tLQpCb2R5ICRBUkdVTUVOVFMK"

	postSkillFiles(t, cfg, `{"op":"catalog"}`, true, http.StatusForbidden)
	postSkillFiles(t, cfg, `{"op":"create","name":"wire","files":{"SKILL.md":{"data":"`+manifest+`"}}}`, true, http.StatusForbidden)
	if _, err := os.Stat(filepath.Join(home, "config", "term-llm", "skills")); !os.IsNotExist(err) {
		t.Fatalf("linked device created skills: %v", err)
	}

	created := postSkillFiles(t, cfg, `{"op":"create","name":"wire","files":{"SKILL.md":{"data":"`+manifest+`"},"run":{"data":"AP8=","executable":true}}}`, false, http.StatusOK)
	if created["name"] != "wire" {
		t.Fatalf("create = %v", created)
	}
	catalog := postSkillFiles(t, cfg, `{"op":"catalog"}`, false, http.StatusOK)["skills"].([]any)
	if entry := catalog[0].(map[string]any); len(catalog) != 1 || entry["editable"] != true || entry["modelInvocable"] != false || entry["userInvocable"] != true {
		t.Fatalf("catalog = %v", catalog)
	}
	tree := postSkillFiles(t, cfg, `{"op":"files","name":"wire"}`, false, http.StatusOK)
	if files := tree["files"].([]any); len(files) != 2 || tree["revision"] == "" {
		t.Fatalf("files = %v", tree)
	}
	read := postSkillFiles(t, cfg, `{"op":"read","name":"wire","path":"run"}`, false, http.StatusOK)
	if read["data"] != "AP8=" || read["revision"] == "" {
		t.Fatalf("read = %v", read)
	}
	postSkillFiles(t, cfg, `{"op":"update","name":"wire","files":{"run":null},"ifMatch":{"run":"stale"}}`, false, http.StatusConflict)
	postSkillFiles(t, cfg, `{"op":"update","name":"wire","files":{"run":null}}`, false, http.StatusBadRequest)
	updated := postSkillFiles(t, cfg, `{"op":"update","name":"wire","files":{"run":null},"ifMatch":{"run":"`+read["revision"].(string)+`"}}`, false, http.StatusOK)
	if revisions := updated["revisions"].(map[string]any); revisions["run"] != nil || len(revisions) != 1 {
		t.Fatalf("update = %v", updated)
	}
	preview := postSkillFiles(t, cfg, `{"op":"preview","files":{"SKILL.md":{"data":"`+manifest+`"}},"args":"now"}`, false, http.StatusOK)
	if !strings.Contains(preview["instructions"].(string), "Body now") {
		t.Fatalf("preview = %v", preview)
	}
	if v := postSkillFiles(t, cfg, `{"op":"validate","files":{"SKILL.md":{"data":"eA=="}}}`, false, http.StatusOK); v["valid"] != false || v["error"] == "" {
		t.Fatalf("validate = %v", v)
	}
	postSkillFiles(t, cfg, `{"op":"read","name":"missing","path":"SKILL.md"}`, false, http.StatusNotFound)
	tree = postSkillFiles(t, cfg, `{"op":"files","name":"wire"}`, false, http.StatusOK)
	renamed := postSkillFiles(t, cfg, `{"op":"rename","name":"wire","newName":"wired","revision":"`+tree["revision"].(string)+`"}`, false, http.StatusOK)
	tree = postSkillFiles(t, cfg, `{"op":"files","name":"wired"}`, false, http.StatusOK)
	postSkillFiles(t, cfg, `{"op":"remove","name":"wired","revision":"`+tree["revision"].(string)+`"}`, false, http.StatusOK)
	if renamed["name"] != "wired" {
		t.Fatalf("rename = %v", renamed)
	}
	if catalog := postSkillFiles(t, cfg, `{"op":"catalog"}`, false, http.StatusOK)["skills"]; len(catalog.([]any)) != 0 {
		t.Fatalf("catalog after removal = %v", catalog)
	}
}

func TestHandlerRejectsMalformedRequests(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	cfg := &config.Config{}
	for _, body := range []string{
		`null`,
		`{"op":"catalog","unexpected":true}`,
		`{"op":"catalog","name":"x"}`,
		`{"op":"files"}`,
		`{"op":"read","name":"x","path":"../../etc/passwd"}`,
		`{"op":"create","name":"x","files":{"SKILL.md":{}}}`,
		`{"op":"create","name":"x","files":{"SKILL.md":{"data":"!"}}}`,
		`{"op":"create","name":"x","files":{"SKILL.md":{"data":""}},"ifMatch":{}}`,
		`{"op":"preview","files":{"SKILL.md":null}}`,
		`{"op":"remove","name":"x"}`,
		`{"op":"shell","name":"x"}`,
	} {
		postSkillFiles(t, cfg, body, false, http.StatusBadRequest)
	}
	r := httptest.NewRequest(http.MethodPost, "/admin/skills/files", strings.NewReader(`{"op":"catalog"}`))
	w := httptest.NewRecorder()
	Handler(cfg)(w, r)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("form-style post = %d", w.Code)
	}
}

// A read-only source is a 409: the Web client treats 403 as an expired login.
func TestHandlerReadOnlyIsAConflict(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	dir := filepath.Join(home, ".skills", "shared")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("---\nname: shared\ndescription: Shared\n---\nBody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{}
	tree := postSkillFiles(t, cfg, `{"op":"files","name":"shared"}`, false, http.StatusOK)
	postSkillFiles(t, cfg, `{"op":"remove","name":"shared","revision":"`+tree["revision"].(string)+`"}`, false, http.StatusConflict)
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
