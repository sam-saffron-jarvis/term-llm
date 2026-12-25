package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/term-llm/term-llm/internal/app/serve/mentionsearch"
	"github.com/term-llm/term-llm/internal/config"
	"github.com/term-llm/term-llm/internal/llm"
	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/llm/engine"
	"github.com/term-llm/term-llm/internal/llm/mockprovider"
	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
	"github.com/term-llm/term-llm/internal/tools"
)

func utf16Len(value string) int {
	return len(utf16.Encode([]rune(value)))
}

func TestMentionSearchUsesSharedParserMatcherAndInsertion(t *testing.T) {
	root := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(root, "types.go"), []byte("package example\n"), 0o644))
	must.NoErr(t, os.Mkdir(filepath.Join(root, "typed"), 0o755))
	must.NoErr(t, os.WriteFile(filepath.Join(root, "typed", "inside.txt"), []byte("inside\n"), 0o644))
	s := &serveServer{worktreeRootFn: func() (string, error) { return root, nil }}
	text := "😀 inspect @typ"
	body, err := json.Marshal(mentionsearch.Request{Text: text, CursorUTF16: utf16Len(text)})
	must.NoErr(t, err)
	req := webtest.JSON(http.MethodPost, "/v1/mentions/search", string(body))
	rr := httptest.NewRecorder()
	s.mentionSearch.Handle(s, resolveRequestSessionID(req), isFirstPartyUIResponseRequest(req), rr, req)
	webtest.Status(t, rr, http.StatusOK)
	var got mentionsearch.Response
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &got))
	if !got.Active || got.Token == nil || got.Token.Query != "typ" || got.Token.StartUTF16 != utf16Len("😀 inspect ") {
		t.Fatalf("token = %#v, active=%v", got.Token, got.Active)
	}
	if len(got.Items) < 2 {
		t.Fatalf("items = %#v, want file and directory", got.Items)
	}
	seen := map[string]mentionsearch.Item{}
	for _, item := range got.Items {
		seen[item.Path] = item
	}
	if seen["types.go"].InsertText != "@types.go" || seen["types.go"].Kind != "file" {
		t.Fatalf("file item = %#v", seen["types.go"])
	}
	if seen["typed"].InsertText != "@typed/" || seen["typed"].Kind != "directory" {
		t.Fatalf("directory item = %#v", seen["typed"])
	}
	matched := false
	for _, segment := range seen["types.go"].Segments {
		matched = matched || segment.Matched
	}
	if !matched {
		t.Fatalf("file match did not include highlighted segments: %#v", seen["types.go"].Segments)
	}
}

func TestMentionSearchRejectsInvalidCursorAndIgnoresEmail(t *testing.T) {
	s := &serveServer{worktreeRootFn: func() (string, error) { return t.TempDir(), nil }}
	for _, tc := range []struct {
		name       string
		request    mentionsearch.Request
		wantStatus int
		wantActive bool
	}{
		{name: "split surrogate", request: mentionsearch.Request{Text: "😀 @a", CursorUTF16: 1}, wantStatus: http.StatusBadRequest},
		{name: "email", request: mentionsearch.Request{Text: "me@example.com", CursorUTF16: len("me@example.com")}, wantStatus: http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(tc.request)
			req := webtest.JSON(http.MethodPost, "/v1/mentions/search", string(body))
			rr := httptest.NewRecorder()
			s.mentionSearch.Handle(s, resolveRequestSessionID(req), isFirstPartyUIResponseRequest(req), rr, req)
			webtest.Status(t, rr, tc.wantStatus)
			if rr.Code == http.StatusOK {
				var got mentionsearch.Response
				must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &got))
				if got.Active != tc.wantActive {
					t.Fatalf("active = %v, want %v", got.Active, tc.wantActive)
				}
			}
		})
	}
}

func TestMentionSearchCapsResultsAtTen(t *testing.T) {
	root := t.TempDir()
	for i := 0; i < 15; i++ {
		name := fmt.Sprintf("file-%02d.txt", i)
		must.NoErr(t, os.WriteFile(filepath.Join(root, name), []byte(name), 0o644))
	}
	s := &serveServer{worktreeRootFn: func() (string, error) { return root, nil }}
	body, _ := json.Marshal(mentionsearch.Request{Text: "@file", CursorUTF16: len("@file"), Limit: 999})
	req := webtest.JSON(http.MethodPost, "/v1/mentions/search", string(body))
	rr := httptest.NewRecorder()
	s.mentionSearch.Handle(s, resolveRequestSessionID(req), isFirstPartyUIResponseRequest(req), rr, req)
	webtest.Status(t, rr, http.StatusOK)
	var got mentionsearch.Response
	must.NoErr(t, json.Unmarshal(rr.Body.Bytes(), &got))
	if len(got.Items) != 10 {
		t.Fatalf("items = %d, want 10", len(got.Items))
	}
}

func TestMentionSearchRejectsUntrustedDraftWorktree(t *testing.T) {
	root := t.TempDir()
	s := &serveServer{worktreeRootFn: func() (string, error) { return root, nil }}
	if _, err := s.resolveMentionSearchRoot(context.Background(), "", t.TempDir()); err == nil {
		t.Fatal("untrusted draft worktree was accepted")
	}
}

func TestHandleResponsesExpandsMentionsServerSide(t *testing.T) {
	root := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(root, "note.txt"), []byte("web mention body\n"), 0o644))
	provider := mockprovider.NewMockProvider("mock").AddTextResponse("ok").AddTextResponse("ok again")
	manager := newServeSessionManager(time.Minute, 2, func(context.Context) (*serveRuntime, error) {
		runtime := &serveRuntime{
			provider:     provider,
			engine:       engine.NewEngine(provider, nil),
			defaultModel: "mock-model",
		}
		runtime.Touch()
		return runtime, nil
	})
	defer manager.Close()
	s := &serveServer{sessionMgr: manager, worktreeRootFn: func() (string, error) { return root, nil }}
	req := webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"inspect @note.txt","client_message_id":"mention-message"}`)
	req.Header.Set("X-Term-LLM-UI-Version", "test")
	rr := webtest.Serve(s.handleResponses, req)
	webtest.Status(t, rr, http.StatusOK)
	if len(provider.Requests) != 1 {
		t.Fatalf("provider requests = %d, want 1", len(provider.Requests))
	}
	providerText := core.MessageText(provider.Requests[0].Messages[len(provider.Requests[0].Messages)-1])
	if !strings.Contains(providerText, "inspect @note.txt") || !strings.Contains(providerText, "web mention body") {
		t.Fatalf("provider text missing server-expanded mention: %q", providerText)
	}

	externalRR := webtest.Serve(s.handleResponses, webtest.JSON(http.MethodPost, "/v1/responses", `{"input":"inspect @note.txt"}`))
	webtest.Status(t, externalRR, http.StatusOK, "external")
	if len(provider.Requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(provider.Requests))
	}
	externalText := core.MessageText(provider.Requests[1].Messages[len(provider.Requests[1].Messages)-1])
	if strings.Contains(externalText, "web mention body") {
		t.Fatalf("external Responses request unexpectedly expanded mentions: %q", externalText)
	}
}

func TestAugmentMessagesWithMentionsKeepsDisplayClean(t *testing.T) {
	root := t.TempDir()
	must.NoErr(t, os.WriteFile(filepath.Join(root, "note.txt"), []byte("mention body\n"), 0o644))
	toolCfg := tools.DefaultToolConfig()
	toolCfg.Enabled = []string{tools.ReadFileToolName}
	toolCfg.BaseDir = root
	toolCfg.ReadDirs = []string{root}
	toolMgr, err := tools.NewToolManager(&toolCfg, &config.Config{})
	must.NoErr(t, err)
	runtime := &serveRuntime{toolMgr: toolMgr}
	messages := []core.Message{core.UserText("inspect @note.txt")}
	(&serveServer{}).augmentMessagesWithMentions(context.Background(), runtime, "", "", messages)
	providerText := core.MessageText(messages[0])
	if !strings.Contains(providerText, "mention body") {
		t.Fatalf("provider text missing mention body: %q", providerText)
	}
	if visible := llm.StripEmbeddedFileText(providerText); visible != "inspect @note.txt" {
		t.Fatalf("visible text = %q", visible)
	}
	before := providerText
	(&serveServer{}).augmentMessagesWithMentions(context.Background(), runtime, "", "", messages)
	if after := core.MessageText(messages[0]); after != before {
		t.Fatalf("mention context duplicated on second expansion:\nbefore=%q\nafter=%q", before, after)
	}

	explicitText := "compare @note.txt" + "\n\n" + llm.EmbeddedFileIntro + "\n\n" +
		llm.FormatEmbeddedFileText("explicit.txt", "text/plain", "explicit body")
	mixed := []core.Message{core.UserText(explicitText)}
	(&serveServer{}).augmentMessagesWithMentions(context.Background(), runtime, "", "", mixed)
	mixedProviderText := core.MessageText(mixed[0])
	if !strings.Contains(mixedProviderText, "explicit body") || !strings.Contains(mixedProviderText, "mention body") {
		t.Fatalf("explicit attachment suppressed mention expansion: %q", mixedProviderText)
	}
	if mixed[0].DisplayText != "compare @note.txt" {
		t.Fatalf("mixed display text = %q", mixed[0].DisplayText)
	}

	stored := *session.NewMessage("session", messages[0], 0)
	if stored.TextContent != "inspect @note.txt" {
		t.Fatalf("persisted visible text = %q", stored.TextContent)
	}
	entries := (&serveServer{}).sessionMessageEntries([]session.Message{stored})
	if len(entries) != 1 {
		t.Fatalf("entries = %#v", entries)
	}
	var visibleText string
	var files []string
	for _, part := range entries[0].Parts {
		switch part.Type {
		case "text":
			visibleText += part.Text
		case "file":
			files = append(files, part.Text)
		}
	}
	if visibleText != "inspect @note.txt" || len(files) != 1 || files[0] != "note.txt" {
		t.Fatalf("serialized visible text/files = %q/%#v", visibleText, files)
	}
}
