package proxy

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/term-llm/term-llm/internal/app/proxy/forwardhttp"
)

const chatGPTSoundMCPPath = "/backend-api/ps/mcp"

type chatGPTSoundVerifiedKey struct{}

type chatGPTSoundVerified struct {
	contentLength int64
}

// New and existing backend presets inherit the account policy when Allow is
// empty. Custom lists replace that default and must name Sound exactly.
func soundMCPAllowed(r activeRoute, relPath string) bool {
	if relPath != "/ps/mcp" {
		return false
	}
	if len(r.Allow) == 0 {
		return r.Profile == "chatgpt-backend" && r.origin == "https://chatgpt.com:443"
	}
	for _, entry := range r.Allow {
		if entry == "POST /ps/mcp" || entry == "POST =/ps/mcp" {
			return true
		}
	}
	return false
}

func (s *Service) guardChatGPTSoundMCP(w http.ResponseWriter, r *http.Request, ar activeRoute, relPath string, deadline time.Time) (int, string, *http.Request) {
	if ar.Account == "" {
		return 0, "", nil
	}
	// Check path first so unrelated requests never touch the account store.
	fullPath := strings.TrimSuffix(ar.target.EscapedPath(), "/") + relPath
	if fullPath != chatGPTSoundMCPPath && !strings.HasPrefix(fullPath, chatGPTSoundMCPPath+"/") {
		return 0, "", nil
	}
	a, err := s.store.account(ar.Account)
	if err != nil || a.Kind != "chatgpt" {
		return 0, "", nil
	}
	if r.Method != http.MethodPost || fullPath != chatGPTSoundMCPPath || r.URL.RawQuery != "" {
		return http.StatusForbidden, "ChatGPT Sound MCP only allows POST /backend-api/ps/mcp without query parameters", nil
	}
	if !soundMCPAllowed(ar, relPath) {
		return http.StatusForbidden, "ChatGPT Sound MCP requires an explicit POST /ps/mcp allow rule on the chatgpt-backend route", nil
	}
	if len(a.operator.Origins) == 0 && ar.origin != "https://chatgpt.com:443" {
		return http.StatusForbidden, "ChatGPT Sound MCP requires https://chatgpt.com upstream", nil
	}
	rebuilt, status, message := forwardhttp.SanitizeChatGPTSoundMCP(w, r, s.opts.MaxBody, deadline)
	if status != 0 {
		return status, message, nil
	}
	ctx := context.WithValue(r.Context(), chatGPTSoundVerifiedKey{}, chatGPTSoundVerified{contentLength: int64(len(rebuilt))})
	next := r.WithContext(ctx)
	next.Body = io.NopCloser(bytes.NewReader(rebuilt))
	next.ContentLength = int64(len(rebuilt))
	next.TransferEncoding = nil
	return 0, "", next
}

func chatGPTSoundRequestVerified(req *http.Request) bool {
	v, ok := req.Context().Value(chatGPTSoundVerifiedKey{}).(chatGPTSoundVerified)
	return ok && req.ContentLength == v.contentLength && v.contentLength > 0
}

func stripChatGPTSoundHeaders(h http.Header) {
	for key := range h {
		lower := strings.ToLower(key)
		if strings.HasPrefix(lower, "mcp-") || strings.HasPrefix(lower, "openai-") || strings.HasPrefix(lower, "x-openai-") || strings.HasPrefix(lower, "x-chatgpt-") {
			delete(h, key)
		}
	}
}
