package llm

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestReadURLToolAutoSpillPolicyBehavior(t *testing.T) {
	origLookup := readURLLookupIP
	readURLLookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
		return []net.IP{net.ParseIP("93.184.216.34")}, nil
	}
	t.Cleanup(func() { readURLLookupIP = origLookup })

	var savedContent string
	var savedExt string
	var savedCalls int
	policy := core.AutoSpillPolicy{
		PreviewLimit: 20000,
		Recovery:     core.SpillRecoveryURI,
		SaveText: func(_ context.Context, ext, content string, _ core.SpillRecoveryMode) string {
			savedCalls++
			savedExt = ext
			savedContent = content
			return "[Saved: spill://1.txt · 50 KiB]"
		},
	}

	makeTool := func(status int, body string) *ReadURLTool {
		tool := NewReadURLTool()
		tool.client = &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == "example.com" {
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     make(http.Header),
						Body:       io.NopCloser(strings.NewReader("ok")),
					}, nil
				}
				return &http.Response{
					StatusCode: status,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			}),
		}
		return tool
	}

	ctx := core.ContextWithAutoSpillPolicy(context.Background(), policy)
	args, _ := json.Marshal(map[string]string{"url": "https://example.com/article"})

	t.Run("small page does not spill", func(t *testing.T) {
		savedCalls = 0
		out, err := makeTool(http.StatusOK, "short page").Execute(ctx, args)
		must.NoErr(t, err)
		if out.SpillNotice != "" || savedCalls != 0 || out.Content != "short page" {
			t.Fatalf("small page = %+v calls=%d", out, savedCalls)
		}
	})

	t.Run("HTTP error page does not spill", func(t *testing.T) {
		savedCalls = 0
		out, err := makeTool(http.StatusInternalServerError, strings.Repeat("E", 30000)).Execute(ctx, args)
		must.NoErr(t, err)
		if out.SpillNotice != "" || savedCalls != 0 {
			t.Fatalf("HTTP error spilled: %+v calls=%d", out, savedCalls)
		}
	})

	t.Run("large Jina page saves exact extracted text including upstream truncation notice", func(t *testing.T) {
		savedCalls, savedContent, savedExt = 0, "", ""
		huge := strings.Repeat("M", maxReadURLChars+500)
		out, err := makeTool(http.StatusOK, huge).Execute(ctx, args)
		must.NoErr(t, err)
		if savedCalls != 1 || savedExt != "txt" || out.SpillNotice != "[Saved: spill://1.txt · 50 KiB]" {
			t.Fatalf("large page spill = %+v calls=%d ext=%q", out, savedCalls, savedExt)
		}
		want := strings.Repeat("M", maxReadURLChars) + readURLTruncationSuffix
		if savedContent != want || out.Content != want {
			t.Fatalf("saved/content mismatch: len(saved)=%d len(want)=%d", len(savedContent), len(want))
		}
	})
}
