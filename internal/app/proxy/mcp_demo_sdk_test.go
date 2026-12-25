package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/term-llm/term-llm/internal/testutil/must"
)

func demoSDKServer(t *testing.T, asJSON bool, reads *atomic.Int32) http.Handler {
	s := mcp.NewServer(&mcp.Implementation{Name: "demo", Version: "1"}, nil)
	t.Cleanup(func() {
		// Bridge restarts intentionally lose the in-memory session mapping.
		for session := range s.Sessions() {
			_ = session.Close()
		}
	})
	mcp.AddTool(s, &mcp.Tool{Name: "read_sample", Description: "Read a fixed sample"}, func(context.Context, *mcp.CallToolRequest, struct{}) (*mcp.CallToolResult, any, error) {
		reads.Add(1)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "sample value"}}}, nil, nil
	})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return s }, &mcp.StreamableHTTPOptions{JSONResponse: asJSON})
}

func demoSDKRead(t *testing.T, client *http.Client, endpoint string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	c := mcp.NewClient(&mcp.Implementation{Name: "reader", Version: "1"}, nil)
	session, err := c.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: client}, nil)
	must.NoErr(t, err, "SDK initialize")
	defer session.Close()
	if session.ID() == "" {
		t.Fatal("missing SDK session")
	}
	tools, err := session.ListTools(ctx, nil)
	if err != nil || len(tools.Tools) != 1 || tools.Tools[0].Name != "read_sample" {
		t.Fatalf("SDK tools/list failed: %v", err)
	}
	result, err := session.CallTool(ctx, &mcp.CallToolParams{Name: "read_sample", Arguments: map[string]any{}})
	if err != nil || result.IsError || len(result.Content) != 1 {
		t.Fatalf("SDK tools/call failed: %v", err)
	}
	if text, ok := result.Content[0].(*mcp.TextContent); !ok || text.Text != "sample value" {
		t.Fatal("unexpected SDK read")
	}
	t.Logf("SDK negotiated %s and completed a read", session.InitializeResult().ProtocolVersion)
}

func TestMCPDemoSDKProfile(t *testing.T) {
	for _, asJSON := range []bool{false, true} {
		t.Run(map[bool]string{false: "SSE", true: "JSON"}[asJSON], func(t *testing.T) {
			var reads, gets, deletes atomic.Int32
			sdk := demoSDKServer(t, asJSON, &reads)
			upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case "GET":
					gets.Add(1)
					w.Header().Set("Allow", "POST, DELETE")
					w.WriteHeader(405)
					return
				case "DELETE":
					deletes.Add(1)
				}
				sdk.ServeHTTP(w, r)
			}))
			defer upstream.Close()
			demoSDKRead(t, upstream.Client(), upstream.URL+"/sample/mcp")
			wire := demoHTTP{t: t, client: upstream.Client(), endpoint: upstream.URL + "/sample/mcp"}
			wire.read()
			wire.send("DELETE", "", 204)
			t.Logf("GET (405): %d, DELETE: %d", gets.Load(), deletes.Load())
			if reads.Load() != 2 || deletes.Load() != 2 {
				t.Fatal("expected a read and session teardown per client")
			}
		})
	}
}

// Exercise a second server profile with no session IDs, no tools, the newer
// wire protocol and a different advertised token endpoint auth method.
const demoProtocol = "2026-07-28"

func demoResourcesServer() http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "resources", Version: "1"}, &mcp.ServerOptions{SupportedProtocolVersions: []string{demoProtocol}})
	srv.AddResource(&mcp.Resource{URI: "sample://one", Name: "sample"}, func(context.Context, *mcp.ReadResourceRequest) (*mcp.ReadResourceResult, error) {
		return &mcp.ReadResourceResult{Contents: []*mcp.ResourceContents{{URI: "sample://one", Text: "resource value"}}}, nil
	})
	return mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
}
func TestMCPDemoStatelessResources(t *testing.T) {
	d := newDemoWithAdmin(t, true, "stateless")
	d.signIn()
	var probe struct {
		Protocol            string
		Capabilities, Tools []string
	}
	d.action("test", nil, &probe)
	if probe.Protocol != demoProtocol || !slices.Contains(probe.Capabilities, "resources") || len(probe.Tools) != 0 {
		t.Fatalf("stateless capabilities: %+v", probe)
	}
	token := d.approve("Resources reader")
	client := d.client()
	local := client.Transport
	client.Transport = demoTransport(func(r *http.Request) (*http.Response, error) {
		req := r.Clone(r.Context())
		req.Header.Set("Authorization", "Bearer "+token)
		return local.RoundTrip(req)
	})
	wire := &mcp.StreamableClientTransport{Endpoint: d.state().ClientURL, HTTPClient: client}
	sdk := mcp.NewClient(&mcp.Implementation{Name: "shelf", Version: "1"}, nil)
	cs, err := sdk.Connect(t.Context(), wire, &mcp.ClientSessionOptions{ProtocolVersion: demoProtocol})
	must.NoErr(t, err)
	defer cs.Close()
	result, err := cs.ReadResource(t.Context(), &mcp.ReadResourceParams{URI: "sample://one"})
	if err != nil || cs.ID() != "" || len(result.Contents) != 1 || result.Contents[0].Text != "resource value" {
		t.Fatal("stateless resources/read failed", err)
	}
}
