package serve

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/hub"
	"github.com/term-llm/term-llm/internal/testutil/must"
	"github.com/term-llm/term-llm/internal/testutil/webtest"
)

func openProjection(t *testing.T) *hub.AttentionProjectionStore {
	t.Helper()
	p, err := hub.OpenAttentionProjectionStore(filepath.Join(t.TempDir(), "attention.db"))
	must.NoErr(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p
}

func seedRows(t *testing.T, s *hub.AttentionProjectionStore, node, store string, a ...hub.SessionActivity) {
	t.Helper()
	must.NoErr(t, s.ReplaceNode(context.Background(), node, store, "", a))
}

func requireKeys(t *testing.T, s *hub.AttentionProjectionStore, want ...string) {
	t.Helper()
	a, _, err := s.List(context.Background())
	must.NoErr(t, err)
	got := make([]string, 0, len(a))
	for _, v := range a {
		got = append(got, v.NodeID+"/"+v.SessionID+"/"+v.Kind+fmt.Sprintf("@%d", v.AttentionSeq))
	}
	sort.Strings(got)
	sort.Strings(want)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

func doClear(h http.Handler, target string) *httptest.ResponseRecorder {
	rec := webtest.Serve(h.ServeHTTP, webtest.JSON(http.MethodPost, target, "{}"))
	return rec
}

func requireClear(t *testing.T, r *httptest.ResponseRecorder, cleared, failed int64) {
	t.Helper()
	webtest.Status(t, r, http.StatusOK, "clear")
	var v struct {
		Cleared int64 `json:"cleared"`
		Failed  int64 `json:"failed"`
	}
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		t.Fatalf("decode %q: %v", r.Body.String(), err)
	}
	if v.Cleared != cleared || v.Failed != failed {
		t.Fatalf("clear = %d/%d, want %d/%d", v.Cleared, v.Failed, cleared, failed)
	}
}

func seenSession(path string) string {
	p := strings.TrimSuffix(path, "/attention/seen")
	return p[strings.LastIndex(p, "/")+1:]
}
