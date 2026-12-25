package mcpbridge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func TestProbeSDKServerWithTools(t *testing.T) {
	const (
		resource = "https://mcp.example.test/v1/mcp"
		token    = "access-token-probe-123"
	)

	modes := []struct {
		name         string
		stateless    bool
		jsonResponse bool
	}{
		{name: "stateless SSE", stateless: true, jsonResponse: false},
		{name: "stateful SSE", stateless: false, jsonResponse: false},
		{name: "stateful JSON", stateless: false, jsonResponse: true},
	}

	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			var toolCalled atomic.Bool
			var getSeen atomic.Bool

			srv := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "fixture-tools", Version: "1.0.0"}, nil)
			type emptyArgs struct{}
			sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "alpha_read", Description: "read alpha"}, func(context.Context, *sdkmcp.CallToolRequest, emptyArgs) (*sdkmcp.CallToolResult, any, error) {
				toolCalled.Store(true)
				return &sdkmcp.CallToolResult{}, nil, nil
			})
			sdkmcp.AddTool(srv, &sdkmcp.Tool{Name: "beta_list", Description: "list beta"}, func(context.Context, *sdkmcp.CallToolRequest, emptyArgs) (*sdkmcp.CallToolResult, any, error) {
				toolCalled.Store(true)
				return &sdkmcp.CallToolResult{}, nil, nil
			})

			streamHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server {
				return srv
			}, &sdkmcp.StreamableHTTPOptions{
				Stateless:                  mode.stateless,
				JSONResponse:               mode.jsonResponse,
				DisableLocalhostProtection: true,
			})

			mcpMux := http.NewServeMux()
			mcpMux.HandleFunc("/v1/mcp", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					getSeen.Store(true)
					http.Error(w, "GET not allowed", http.StatusMethodNotAllowed)
					return
				}
				if r.Header.Get("Authorization") != "Bearer "+token {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				streamHandler.ServeHTTP(w, r)
			})

			client := newHermeticHostClient(t, map[string]http.Handler{"mcp.example.test": mcpMux})
			got, err := Probe(context.Background(), client, resource, token)
			must.NoErr(t, err, "Probe failed")
			if getSeen.Load() {
				t.Fatal("Probe must disable standalone GET SSE streams")
			}
			if toolCalled.Load() {
				t.Fatal("Probe must never invoke tools/call")
			}
			if got.Protocol == "" {
				t.Fatal("expected negotiated protocol version")
			}
			if !slices.Contains(got.Capabilities, "tools") {
				t.Fatalf("Capabilities = %v, want tools", got.Capabilities)
			}
			if got.Partial {
				t.Fatalf("Partial = true, want false")
			}
			if len(got.Tools) != 2 || !slices.Contains(got.Tools, "alpha_read") || !slices.Contains(got.Tools, "beta_list") {
				t.Fatalf("Tools = %v, want [alpha_read beta_list]", got.Tools)
			}
		})
	}
}

func TestProbeServerWithoutToolsDoesNotCallToolsList(t *testing.T) {
	const (
		resource = "https://mcp.example.test/resources-only"
		token    = "access-token-resources"
	)

	var toolsListCalled atomic.Bool
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/resources-only", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "server/discover":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "method not found"},
			})
		case "initialize":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities": map[string]any{
						"resources": map[string]any{},
						"prompts":   map[string]any{},
					},
					"serverInfo": map[string]any{"name": "res-only", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			toolsListCalled.Store(true)
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"error":   map[string]any{"code": -32601, "message": "tools not supported"},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	client := newHermeticHostClient(t, map[string]http.Handler{"mcp.example.test": mcpMux})
	got, err := Probe(context.Background(), client, resource, token)
	must.NoErr(t, err, "Probe failed on no-tools server")
	if toolsListCalled.Load() {
		t.Fatal("Probe must not request tools/list when tools capability is absent")
	}
	if got.Protocol != "2025-11-25" {
		t.Fatalf("Protocol = %q, want 2025-11-25", got.Protocol)
	}
	if !slices.Equal(got.Capabilities, []string{"prompts", "resources"}) {
		t.Fatalf("Capabilities = %v, want [prompts resources]", got.Capabilities)
	}
	if len(got.Tools) != 0 || got.Tools == nil {
		t.Fatalf("Tools = %#v, want empty non-nil slice", got.Tools)
	}
	if got.Partial {
		t.Fatal("Partial = true, want false")
	}
}

func TestProbeBoundedPaginationAndPartialFlag(t *testing.T) {
	const (
		resource = "https://mcp.example.test/paged"
		token    = "access-token-paged"
	)

	var listCalls atomic.Int32
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/paged", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Method {
		case "server/discover":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": "method not found"},
			})
		case "initialize":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "paged", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			page := int(listCalls.Add(1))
			tools := make([]map[string]any, 0, 12)
			for i := 0; i < 12; i++ {
				tools = append(tools, map[string]any{
					"name":        fmt.Sprintf("tool_%d_%d", page, i),
					"inputSchema": map[string]any{"type": "object"},
				})
			}
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools":      tools,
					"nextCursor": fmt.Sprintf("cursor-%d", page+1),
				},
			})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	})

	client := newHermeticHostClient(t, map[string]http.Handler{"mcp.example.test": mcpMux})
	got, err := Probe(context.Background(), client, resource, token)
	must.NoErr(t, err, "Probe failed")
	if !got.Partial {
		t.Fatal("expected Partial = true when tool count exceeds bound")
	}
	if len(got.Tools) != maxProbeTools {
		t.Fatalf("len(Tools) = %d, want %d", len(got.Tools), maxProbeTools)
	}
	if listCalls.Load() > maxProbeToolPages {
		t.Fatalf("tools/list calls = %d, exceeded max pages %d", listCalls.Load(), maxProbeToolPages)
	}
}

func TestProbeRejectsRepeatedCursorLoop(t *testing.T) {
	const (
		resource = "https://mcp.example.test/loop"
		token    = "access-token-loop"
	)

	var listCalls atomic.Int32
	mcpMux := http.NewServeMux()
	mcpMux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "server/discover":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"error": map[string]any{"code": -32601, "message": "not found"},
			})
		case "initialize":
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"protocolVersion": "2025-11-25",
					"capabilities":    map[string]any{"tools": map[string]any{}},
					"serverInfo":      map[string]any{"name": "loop", "version": "1.0.0"},
				},
			})
		case "notifications/initialized":
			w.WriteHeader(http.StatusAccepted)
		case "tools/list":
			listCalls.Add(1)
			writeOAuthTestJSON(w, http.StatusOK, map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{
					"tools":      []map[string]any{{"name": "t1", "inputSchema": map[string]any{"type": "object"}}},
					"nextCursor": "same-cursor",
				},
			})
		}
	})

	client := newHermeticHostClient(t, map[string]http.Handler{"mcp.example.test": mcpMux})
	got, err := Probe(context.Background(), client, resource, token)
	must.NoErr(t, err, "Probe failed")
	if !got.Partial {
		t.Fatal("expected Partial = true on repeated cursor")
	}
	if listCalls.Load() != 2 {
		t.Fatalf("listCalls = %d, want 2 (stop on repeated cursor)", listCalls.Load())
	}
}

func TestProbeFailureSanitizationAndBounds(t *testing.T) {
	const (
		resource = "https://mcp.example.test/fail"
		token    = "secret-bearer-token-value"
	)

	cases := []struct {
		name       string
		handler    http.HandlerFunc
		wantSubstr string
	}{
		{
			name: "401 unauthorized sanitized",
			handler: func(w http.ResponseWriter, r *http.Request) {
				writeOAuthTestJSON(w, http.StatusUnauthorized, map[string]any{
					"jsonrpc": "2.0", "id": 1,
					"error": map[string]any{"code": -32000, "message": "UPSTREAM_LEAK_TEXT"},
				})
			},
			wantSubstr: "HTTP 401",
		},
		{
			name: "403 forbidden sanitized",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("UPSTREAM_LEAK_TEXT"))
			},
			wantSubstr: "HTTP 403",
		},
		{
			name: "redirect disallowed",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "https://other.example.test/fail", http.StatusFound)
			},
			wantSubstr: "redirect",
		},
		{
			name: "oversize response body rejected",
			handler: func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(strings.Repeat("x", maxProbeBodyBytes+10)))
			},
			wantSubstr: "maximum size",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mcpMux := http.NewServeMux()
			mcpMux.HandleFunc("/fail", tc.handler)
			client := newHermeticHostClient(t, map[string]http.Handler{"mcp.example.test": mcpMux})
			_, err := Probe(context.Background(), client, resource, token)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantSubstr)
			}
			if !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("err = %q, want substring %q", err.Error(), tc.wantSubstr)
			}
			if strings.Contains(err.Error(), "UPSTREAM_LEAK_TEXT") || strings.Contains(err.Error(), token) {
				t.Fatalf("error leaked upstream or token content: %q", err.Error())
			}
		})
	}

	// Input validation.
	noopClient := &http.Client{Transport: oauthTestRoundTripper(func(*http.Request) (*http.Response, error) {
		t.Fatal("network must not be called for invalid probe input")
		return nil, nil
	})}
	if _, err := Probe(context.Background(), noopClient, "http://mcp.example.test/fail", token); err == nil {
		t.Fatal("expected error for non-HTTPS resource")
	}
	if _, err := Probe(context.Background(), noopClient, resource, "bad token with space"); err == nil {
		t.Fatal("expected error for invalid access token")
	}
}
