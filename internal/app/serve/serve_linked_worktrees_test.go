package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/term-llm/term-llm/internal/session"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func peerRequestExpect(client *http.Client, method, path string, body io.Reader, status int, contentType, contains string) (string, error) {
	request, err := http.NewRequest(method, "http://peer"+path, body)
	if err != nil {
		return "", err
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return "", err
	}
	if response.StatusCode != status || !strings.Contains(response.Header.Get("Content-Type"), contentType) || (contains != "" && !strings.Contains(string(data), contains)) {
		return "", fmt.Errorf("%s %s = %d content-type=%q body=%q", method, path, response.StatusCode, response.Header.Get("Content-Type"), data)
	}
	return string(data), nil
}

func TestWorktreesAcrossPairedTransport(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("TERM_LLM_WORKTREE_SETUP", "")
	outside := newGitRepoForBindingTest(t)

	type worktreePairedCase struct {
		projects  bool
		repo      string
		path      string
		client    *http.Client
		closePeer func()
	}
	cases := make([]worktreePairedCase, 2)
	for i, projects := range []bool{false, true} {
		repo := newGitRepoForBindingTest(t)
		path := "/chat/v1/worktrees"
		client, closePeer := mountedPeerServeFixture(t, "/chat", func(s *serveServer) {
			s.startupDir = repo
			s.projectsEnabled = projects
			conversation := &session.Session{ID: "worktree-session", Origin: session.OriginWeb, CWD: repo}
			if projects {
				s.startupDir = t.TempDir()
				p := &session.Project{Name: "Paired", CanonicalDir: repo}
				store, _ := s.projectStore()
				must.NoErr(t, store.CreateProject(context.Background(), p))
				conversation.ProjectID = p.ID
				path = "/chat/v1/projects/" + p.ID + "/worktrees"
			}
			createDirectorySession(t, s.store, conversation)
		})
		cases[i] = worktreePairedCase{projects: projects, repo: repo, path: path, client: client, closePeer: closePeer}
	}
	t.Cleanup(func() {
		var closeWG sync.WaitGroup
		for _, tc := range cases {
			if tc.closePeer == nil {
				continue
			}
			closeWG.Add(1)
			go func(fn func()) {
				defer closeWG.Done()
				fn()
			}(tc.closePeer)
		}
		closeWG.Wait()
	})

	errs := make([]error, len(cases))
	var wg sync.WaitGroup
	for i, tc := range cases {
		wg.Add(1)
		go func(i int, tc worktreePairedCase) {
			defer wg.Done()
			if _, err := peerRequestExpect(tc.client, http.MethodGet, "/chat/v1/capabilities", nil, 200, "application/json", `"worktrees":{"enabled":true}`); err != nil {
				errs[i] = err
				return
			}
			if _, err := peerRequestExpect(tc.client, http.MethodGet, tc.path, nil, 200, "application/json", tc.repo); err != nil {
				errs[i] = err
				return
			}
			body, err := peerRequestExpect(tc.client, http.MethodPost, tc.path, strings.NewReader(`{"name":"paired","clean":true}`), 200, "application/json", "paired")
			if err != nil {
				errs[i] = err
				return
			}
			var data struct{ Worktree worktreeRow }
			if err := json.Unmarshal([]byte(body), &data); err != nil {
				errs[i] = err
				return
			}
			for _, dir := range []string{data.Worktree.Dir, ""} {
				req, err := http.NewRequest(http.MethodPost, "http://peer"+tc.path+"/switch", strings.NewReader(`{"dir":`+mustJSONQuote(dir)+`}`))
				if err != nil {
					errs[i] = err
					return
				}
				req.Header.Set(requestSessionIDHeader, "worktree-session")
				req.Header.Set("Content-Type", "application/json")
				resp, err := tc.client.Do(req)
				if err != nil {
					errs[i] = err
					return
				}
				var moved struct {
					WorktreeDir string `json:"worktree_dir"`
					CWD         string `json:"cwd"`
				}
				err = json.NewDecoder(resp.Body).Decode(&moved)
				resp.Body.Close()
				if err != nil || resp.StatusCode != 200 || moved.WorktreeDir != dir || moved.CWD == "" {
					errs[i] = fmt.Errorf("switch %q: HTTP %d, workspace=%+v, err=%v", dir, resp.StatusCode, moved, err)
					return
				}
			}
			if err := os.WriteFile(filepath.Join(data.Worktree.Dir, "file.txt"), []byte("peer patch\n"), 0600); err != nil {
				errs[i] = err
				return
			}
			if _, err := peerRequestExpect(tc.client, http.MethodGet, tc.path+"/diff?dir="+url.QueryEscape(data.Worktree.Dir), nil, 200, "application/json", "peer patch"); err != nil {
				errs[i] = err
				return
			}
			if _, err := peerRequestExpect(tc.client, http.MethodGet, tc.path+"/diff?dir="+url.QueryEscape(outside), nil, 400, "application/json", "not managed"); err != nil {
				errs[i] = err
				return
			}
			if tc.projects {
				if _, err := peerRequestExpect(tc.client, http.MethodGet, "/chat/v1/worktrees", nil, 403, "application/json", "project_required"); err != nil {
					errs[i] = err
					return
				}
			} else {
				if _, err := peerRequestExpect(tc.client, http.MethodPost, "/chat/v1/responses", strings.NewReader(`{"input":"hello","worktree_dir":`+mustJSONQuote(outside)+`}`), 400, "application/json", "invalid_worktree"); err != nil {
					errs[i] = err
					return
				}
			}
			if _, err := peerRequestExpect(tc.client, http.MethodDelete, tc.path+"?force=1&dir="+url.QueryEscape(data.Worktree.Dir), nil, 200, "application/json", `"ok":true`); err != nil {
				errs[i] = err
				return
			}
		}(i, tc)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("projects=%t: %v", cases[i].projects, err)
		}
	}
}
