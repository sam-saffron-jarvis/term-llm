package bedrock

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/term-llm/term-llm/internal/llm/core"
	"github.com/term-llm/term-llm/internal/proxyclient"
)

const lunaProfile = "global.openai.gpt-6-luna"

var openAIModelMap = map[string]string{
	"luna":      lunaProfile,
	"deep-high": "us.openai.gpt-6.2-sol",
	"haiku":     "arn:aws:bedrock:us-west-2:1:application-inference-profile/haiku",
}

const responsesReply = `event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[]}}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"id":"rs_1","type":"reasoning","summary":[{"type":"summary_text","text":"Greeting"}],"encrypted_content":"enc_1"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":1,"delta":"hi"}

event: response.completed
data: {"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"output_tokens":5,"input_tokens_details":{"cached_tokens":4,"cache_write_tokens":3}}}}

`

type sentRequest struct {
	path    string
	header  http.Header
	body    map[string]any
	refusal string // when set, every request is refused with this text
}

// captureBedrock sends AWS traffic to a server that records the last request,
// answers Responses calls and refuses the rest.
func captureBedrock(t *testing.T) *sentRequest {
	t.Helper()
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "none"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "")
	sent := &sentRequest{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent.path, sent.header, sent.body = r.URL.EscapedPath(), r.Header.Clone(), nil
		data, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(data, &sent.body)
		if sent.refusal != "" {
			http.Error(w, sent.refusal, http.StatusForbidden)
			return
		}
		if !strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"message":"stop"}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, responsesReply)
	}))
	t.Cleanup(ts.Close)
	target, _ := url.Parse(ts.URL)
	original := http.DefaultTransport
	http.DefaultTransport = goldenRedirectTransport{target: target, base: original.(*http.Transport).Clone()}
	t.Cleanup(func() { http.DefaultTransport = original })
	return sent
}

func streamBedrock(t *testing.T, p *Provider, req core.Request) []core.Event {
	t.Helper()
	if req.Messages == nil {
		req.Messages = []core.Message{core.UserText("hi")}
	}
	stream, err := p.Stream(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return drainGoldenStream(t, stream)
}

func newTestProvider(t *testing.T, model string, headers map[string]string) *Provider {
	t.Helper()
	p, err := New(model, "us-west-2", "", "AKID", "secret", "", openAIModelMap, headers)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestBedrockSendsOpenAIModelsToResponses(t *testing.T) {
	sent := captureBedrock(t)
	const responses = "/openai/v1/responses"
	for _, tc := range []struct {
		name, configured, requested, effort   string
		wantPath, wantModel, wantEffort, note string
	}{
		{name: "alias", configured: "luna", wantPath: responses, wantModel: lunaProfile},
		{name: "engine repeats the configured name", configured: "luna", requested: "luna", wantPath: responses, wantModel: lunaProfile},
		{name: "alias with effort", configured: "luna-high", requested: "luna-high", wantPath: responses, wantModel: lunaProfile, wantEffort: "high"},
		{name: "configured effort applies to the bare model", configured: "luna-high", requested: "luna", wantPath: responses, wantModel: lunaProfile, wantEffort: "high"},
		{name: "request effort wins", configured: "luna-high", requested: "luna-low", effort: "none", wantPath: responses, wantModel: lunaProfile, wantEffort: "none"},
		{name: "alias that ends in an effort", configured: "deep-high", wantPath: responses, wantModel: "us.openai.gpt-6.2-sol"},
		{name: "full ID", configured: lunaProfile, wantPath: responses, wantModel: lunaProfile},
		{name: "full ID with effort", configured: "global.openai.gpt-6.2-sol-xhigh", wantPath: responses, wantModel: "global.openai.gpt-6.2-sol", wantEffort: "xhigh"},
		{name: "ID without a region prefix", configured: "openai.gpt-oss-120b-1:0", wantPath: responses, wantModel: "openai.gpt-oss-120b-1:0"},
		{name: "switch from Claude ignores its effort", configured: "claude-opus-4-6-high", requested: "luna", wantPath: responses, wantModel: lunaProfile},
		{name: "switch to Claude", configured: "luna-high", requested: "claude-sonnet-4-6", wantPath: "/model/us.anthropic.claude-sonnet-4-6/invoke-with-response-stream"},
		{name: "Claude application profile", configured: "haiku", wantPath: "/model/" + url.QueryEscape(openAIModelMap["haiku"]) + "/invoke-with-response-stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamBedrock(t, newTestProvider(t, tc.configured, nil), core.Request{Model: tc.requested, ReasoningEffort: tc.effort})
			if sent.path != tc.wantPath {
				t.Fatalf("path = %q, want %q", sent.path, tc.wantPath)
			}
			if tc.wantModel == "" {
				return
			}
			reasoning, _ := sent.body["reasoning"].(map[string]any)
			effort, _ := reasoning["effort"].(string)
			if sent.body["model"] != tc.wantModel || effort != tc.wantEffort || reasoning["summary"] != "auto" {
				t.Errorf("model = %v, reasoning = %v, want %q with effort %q", sent.body["model"], reasoning, tc.wantModel, tc.wantEffort)
			}
		})
	}
}

func TestBedrockOpenAIRequestAndReply(t *testing.T) {
	sent := captureBedrock(t)
	p := newTestProvider(t, "luna", map[string]string{"OpenAI-Project": "proj_1", "anthropic-beta": "claude-only"})
	events := streamBedrock(t, p, core.Request{
		SessionID: "session-1",
		Search:    true,
		Tools:     []core.ToolSpec{{Name: "shell", Schema: map[string]any{"type": "object"}}},
	})

	// Without store: false AWS keeps every exchange for 30 days.
	if sent.body["store"] != false || sent.body["prompt_cache_key"] != "session-1" {
		t.Errorf("store = %v, prompt_cache_key = %v", sent.body["store"], sent.body["prompt_cache_key"])
	}
	if include, _ := json.Marshal(sent.body["include"]); string(include) != `["reasoning.encrypted_content"]` {
		t.Errorf("include = %s", include)
	}
	tools, _ := sent.body["tools"].([]any)
	if len(tools) != 1 || tools[0].(map[string]any)["name"] != "shell" {
		t.Errorf("tools = %v, want only the function tool", tools)
	}

	auth := sent.header.Get("Authorization")
	if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 ") || !strings.Contains(auth, "openai-project") || sent.header.Get("OpenAI-Project") != "proj_1" {
		t.Errorf("configured project not signed: %q, %q", auth, sent.header.Get("OpenAI-Project"))
	}
	for _, name := range []string{"Anthropic-Beta", "Session_id"} {
		if values := sent.header.Values(name); len(values) != 0 {
			t.Errorf("%s = %q, want none", name, values)
		}
	}

	var text string
	var usage *core.Usage
	var reasoningID, encrypted string
	for _, event := range events {
		switch event.Type {
		case core.EventTextDelta:
			text += event.Text
		case core.EventReasoningDelta:
			if event.ReasoningEncryptedContent != "" {
				reasoningID, encrypted = event.ReasoningItemID, event.ReasoningEncryptedContent
			}
		case core.EventUsage:
			usage = event.Use
		case core.EventError:
			t.Fatalf("stream error: %v", event.Err)
		}
	}
	if text != "hi" || reasoningID != "rs_1" || encrypted != "enc_1" {
		t.Errorf("text = %q, reasoning = %q %q", text, reasoningID, encrypted)
	}
	if usage == nil || usage.CachedInputTokens != 4 || usage.CacheWriteTokens != 3 || usage.OutputTokens != 5 || usage.Billing.PriceModel != "amazon-bedrock/"+lunaProfile {
		t.Errorf("usage = %+v", usage)
	}
}

// Each API rejects a request that replays reasoning the other family wrote, so
// a session could not switch between the two models.
func TestBedrockModelSwitchDropsForeignReasoning(t *testing.T) {
	sent := captureBedrock(t)
	history := []core.Message{
		core.UserText("one"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "from luna", ReasoningItemID: "rs_1", ReasoningEncryptedContent: "luna-reasoning"}}},
		core.UserText("two"),
		{Role: core.RoleAssistant, Parts: []core.Part{{Type: core.PartText, Text: "from haiku", ReasoningEncryptedContent: "haiku-signature"}}},
		core.UserText("three"),
	}
	for model, foreign := range map[string]string{"luna": "haiku-signature", "haiku": "luna-reasoning"} {
		own := map[string]string{"luna": "luna-reasoning", "haiku": "haiku-signature"}[model]
		streamBedrock(t, newTestProvider(t, model, nil), core.Request{Messages: history})
		body, _ := json.Marshal(sent.body)
		if got := string(body); strings.Contains(got, foreign) || !strings.Contains(got, own) || !strings.Contains(got, "from luna") || !strings.Contains(got, "from haiku") {
			t.Errorf("%s request = %s, want both replies and only its own reasoning", model, got)
		}
	}
	if history[1].Parts[0].ReasoningEncryptedContent == "" || history[3].Parts[0].ReasoningEncryptedContent == "" {
		t.Error("the session's own history was changed")
	}
}

func TestBedrockOpenAIFiles(t *testing.T) {
	sent := captureBedrock(t)
	file := func(name, mediaType string) core.Part {
		return core.Part{Type: core.PartFile, Text: "[uploaded " + name + "]", FileData: &core.ToolFileData{Filename: name, MediaType: mediaType, Base64: "AAAA"}}
	}
	streamBedrock(t, newTestProvider(t, "luna", nil), core.Request{Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{
		file("report.pdf", "application/pdf"),
		file("report.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"),
	}}}})
	body, _ := json.Marshal(sent.body["input"])
	if got := string(body); strings.Count(got, `"input_file"`) != 1 || !strings.Contains(got, "data:application/pdf;base64,AAAA") || !strings.Contains(got, "report.docx") {
		t.Errorf("input = %s, want the PDF as a file and the other document as a note", got)
	}
}

func TestBedrockOpenAIAuthentication(t *testing.T) {
	sent := captureBedrock(t)
	t.Setenv("AWS_BEARER_TOKEN_BEDROCK", "bedrock-api-key")
	streamBedrock(t, newTestProvider(t, "luna", map[string]string{"OpenAI-Project": "proj_1"}), core.Request{})
	if got := sent.header.Get("Authorization"); got != "Bearer bedrock-api-key" || sent.header.Get("OpenAI-Project") != "proj_1" {
		t.Errorf("API key request: Authorization = %q, project = %q", got, sent.header.Get("OpenAI-Project"))
	}

	// The proxy owns the AWS credentials and the project.
	const root = "https://bedrock-responses-proxy.example/bedrock-work"
	if err := proxyclient.Register([]proxyclient.Binding{{Root: root, Kind: "aws-sigv4", Token: "proxy-token"}}); err != nil {
		t.Fatal(err)
	}
	p, err := NewWithBaseURL("luna", "", "", "", "", "", openAIModelMap, map[string]string{"OpenAI-Project": "proj_local"}, root+"/")
	if err != nil {
		t.Fatal(err)
	}
	streamBedrock(t, p, core.Request{})
	if sent.path != "/bedrock-work/openai/v1/responses" || sent.header.Get("Authorization") != "Bearer proxy-token" || sent.header.Get("OpenAI-Project") != "" {
		t.Errorf("proxy request: path = %q, headers = %v", sent.path, sent.header)
	}

	// The reason must reach the user: an older proxy refuses this path.
	sent.refusal = "route policy denied request"
	if _, err := p.Stream(context.Background(), core.Request{Messages: []core.Message{core.UserText("hi")}}); err == nil || !strings.Contains(err.Error(), "bedrock API error (status 403): "+sent.refusal) {
		t.Errorf("refused request error = %v, want the proxy's reason", err)
	}
}

func TestBedrockOpenAIIdentity(t *testing.T) {
	captureBedrock(t)
	for _, tc := range []struct {
		model, name string
		hosted      bool
	}{
		{"luna", "Bedrock (global.openai.gpt-6-luna, us-west-2)", false},
		{"luna-high", "Bedrock (global.openai.gpt-6-luna, effort=high, us-west-2)", false},
		{"claude-sonnet-4-6", "Bedrock (us.anthropic.claude-sonnet-4-6, us-west-2)", true},
	} {
		p := newTestProvider(t, tc.model, nil)
		caps := p.Capabilities()
		if p.Name() != tc.name || caps.NativeWebSearch != tc.hosted || caps.NativeWebFetch != tc.hosted || !caps.ToolCalls || !caps.SupportsToolChoice {
			t.Errorf("%s: name = %q, capabilities = %+v", tc.model, p.Name(), caps)
		}
	}
}
